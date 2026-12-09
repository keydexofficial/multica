-- Self-hosted VCS pull requests: the provider's mergeability verdict, using
-- the same vocabulary as the GitHub integration's `mergeable` field
-- ("mergeable" / "conflicting"; NULL means the provider has not decided).
-- Mirrored from the pull/merge request webhook payload; UpsertVCSPullRequest
-- keeps the last verdict when a payload omits it.
ALTER TABLE vcs_pull_request ADD COLUMN IF NOT EXISTS mergeable TEXT;
