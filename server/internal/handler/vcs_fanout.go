package handler

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/multica-ai/multica/server/internal/integrations/vcs"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

const vcsSystemWebhookPathTemplate = "/api/webhooks/vcs/system/{provider}"

func (h *Handler) vcsSystemWebhookSecret() string {
	return strings.TrimSpace(os.Getenv("MULTICA_VCS_SYSTEM_WEBHOOK_SECRET"))
}

// vcsSystemWebhookURLTemplate is the instance-wide webhook URL shown in
// Settings → Code. {provider} is replaced by the Git provider kind.
func (h *Handler) vcsSystemWebhookURLTemplate() string {
	base := strings.TrimRight(h.cfg.PublicURL, "/")
	if base == "" {
		return ""
	}
	return base + vcsSystemWebhookPathTemplate
}

// isVCSFanoutConfigured reports whether this deployment can accept
// instance-wide system webhooks. Access-token decryption is required because
// fan-out verifies repository readability per matched workspace.
func (h *Handler) isVCSFanoutConfigured() bool {
	return h.isVCSAvailable() && h.isVCSConfigured() && h.vcsSystemWebhookSecret() != ""
}

// HandleVCSSystemWebhook (POST /api/webhooks/vcs/system/{provider}) accepts one
// instance-wide webhook (Gitea/Forgejo system webhook, or a GitLab System Hook)
// and dispatches each pull request / commit status to every workspace that
// registered the event's repository. The deployment-level secret authenticates
// the delivery; the provider adapter verifies it with its own signature scheme.
func (h *Handler) HandleVCSSystemWebhook(w http.ResponseWriter, r *http.Request) {
	if !h.isVCSFanoutConfigured() {
		writeError(w, http.StatusNotFound, "unknown connection")
		return
	}
	provider, ok := vcs.For(chi.URLParam(r, "provider"))
	if !ok {
		writeError(w, http.StatusNotFound, "unknown connection")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 10<<20)) // 10 MiB cap
	if err != nil {
		writeError(w, http.StatusBadRequest, "read body failed")
		return
	}
	if !provider.VerifySignature(h.vcsSystemWebhookSecret(), r.Header, body) {
		writeError(w, http.StatusUnauthorized, "invalid signature")
		return
	}

	switch provider.EventKind(r.Header, body) {
	case vcs.EventPullRequest:
		ev, err := provider.ParsePullRequest(body)
		if err != nil {
			slog.Warn("vcs fanout: bad pull_request payload", "provider", provider.Kind(), "err", err)
			break
		}
		if ev.RepoOwner == "" || ev.RepoName == "" {
			slog.Warn("vcs fanout: pull_request missing repo identity", "provider", provider.Kind())
			break
		}
		if err := h.fanoutVCSPullRequest(r.Context(), provider, ev); err != nil {
			slog.Warn("vcs fanout: dispatch pull_request failed", "provider", provider.Kind(), "err", err)
			writeError(w, http.StatusServiceUnavailable, "repository access lookup failed")
			return
		}
	case vcs.EventCIStatus:
		ev, err := provider.ParseCIStatus(body)
		if err != nil {
			slog.Warn("vcs fanout: bad status payload", "provider", provider.Kind(), "err", err)
			break
		}
		if ev.RepoOwner == "" || ev.RepoName == "" {
			// Matching by sha alone could mix statuses from a same-sha commit in
			// another repository, so an event without repository identity is
			// acknowledged but not mirrored.
			slog.Warn("vcs fanout: status missing repo identity", "provider", provider.Kind())
			break
		}
		if err := h.fanoutVCSCIStatus(r.Context(), provider, ev); err != nil {
			slog.Warn("vcs fanout: dispatch status failed", "provider", provider.Kind(), "err", err)
			writeError(w, http.StatusServiceUnavailable, "repository access lookup failed")
			return
		}
	default:
		// Acknowledge unmodelled events so the provider doesn't flag the hook.
	}
	w.WriteHeader(http.StatusAccepted)
}

func (h *Handler) fanoutVCSPullRequest(ctx context.Context, provider vcs.Provider, ev vcs.PullRequestEvent) error {
	lookupCtx, cancel := context.WithTimeout(ctx, vcsWebhookLookupBudget)
	defer cancel()
	targets, err := h.vcsFanoutTargets(lookupCtx, provider, ev.RepoOwner, ev.RepoName)
	if err != nil {
		return err
	}
	for _, conn := range targets {
		pr := h.fillVCSPullRequestStats(lookupCtx, conn, provider, ev)
		h.mirrorVCSPullRequest(ctx, conn, pr)
	}
	return nil
}

func (h *Handler) fanoutVCSCIStatus(ctx context.Context, provider vcs.Provider, ev vcs.CIStatusEvent) error {
	lookupCtx, cancel := context.WithTimeout(ctx, vcsWebhookLookupBudget)
	defer cancel()
	targets, err := h.vcsFanoutTargets(lookupCtx, provider, ev.RepoOwner, ev.RepoName)
	if err != nil {
		return err
	}
	for _, conn := range targets {
		h.mirrorVCSCIStatus(ctx, conn, ev)
	}
	return nil
}

// vcsFanoutProviderKinds maps the URL segment's provider to the connection
// provider labels it serves. Forgejo and Gitea are wire-identical, and the
// connect form cannot verify which of the two an instance really is, so
// either segment serves connections registered as either label.
func vcsFanoutProviderKinds(kind vcs.Kind) []string {
	switch kind {
	case vcs.KindGitea, vcs.KindForgejo:
		return []string{string(vcs.KindGitea), string(vcs.KindForgejo)}
	default:
		return []string{string(kind)}
	}
}

// vcsFanoutTargets returns the connections that should receive an event for
// owner/name: same provider family, the repository registered in the
// workspace, and readable by the connection's token. Lookup failures are
// returned so the delivery can be retried; unmatched or unreadable
// repositories are skipped.
func (h *Handler) vcsFanoutTargets(ctx context.Context, provider vcs.Provider, owner, name string) ([]db.VcsConnection, error) {
	rows, err := h.Queries.ListVCSConnectionsByProviderWithRepos(ctx, vcsFanoutProviderKinds(provider.Kind()))
	if err != nil {
		return nil, fmt.Errorf("vcs fanout: list connections: %w", err)
	}
	checker, hasChecker := provider.(vcs.RepositoryAccessChecker)
	targets := make([]db.VcsConnection, 0, len(rows))
	for _, row := range rows {
		if !systemHookRepoAllowed(row.Repos, row.InstanceUrl, owner, name) {
			continue
		}
		conn := vcsConnectionFromFanoutRow(row)
		if hasChecker {
			token, err := h.openVCSSecret(conn.AccessTokenEncrypted)
			if err != nil {
				return nil, fmt.Errorf("vcs fanout: open access token: %w", err)
			}
			if token == "" {
				continue
			}
			readable, err := checker.RepositoryReadable(ctx, conn.InstanceUrl, owner, name, token)
			if err != nil {
				return nil, fmt.Errorf("vcs fanout: repository access lookup: %w", err)
			}
			if !readable {
				continue
			}
		}
		targets = append(targets, conn)
	}
	return targets, nil
}

func vcsConnectionFromFanoutRow(row db.ListVCSConnectionsByProviderWithReposRow) db.VcsConnection {
	return db.VcsConnection{
		ID:                     row.ID,
		WorkspaceID:            row.WorkspaceID,
		Provider:               row.Provider,
		InstanceUrl:            row.InstanceUrl,
		AccountLogin:           row.AccountLogin,
		AccessTokenEncrypted:   row.AccessTokenEncrypted,
		WebhookSecretEncrypted: row.WebhookSecretEncrypted,
		ConnectedByID:          row.ConnectedByID,
		CreatedAt:              row.CreatedAt,
		UpdatedAt:              row.UpdatedAt,
	}
}
