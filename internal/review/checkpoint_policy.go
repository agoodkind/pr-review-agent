package review

import (
	"crypto/sha256"
	"fmt"

	"goodkind.io/pr-review-agent/internal/diff"
	"goodkind.io/pr-review-agent/internal/githubapp"
	"goodkind.io/pr-review-agent/internal/marker"
	"goodkind.io/pr-review-agent/internal/reviewrules"
)

func bindCheckpointPolicy(
	state marker.State,
	pullRequest githubapp.PullRequest,
	policy reviewrules.Policy,
	settings reviewSettings,
) marker.State {
	revision := fmt.Sprintf(
		"%s\x00%s\x00%s\x00%s\x00%d",
		policy.Fingerprint(),
		pullRequest.Base,
		pullRequest.Head,
		diff.PullRequestRevision(pullRequest),
		settings.minimumImportance,
	)
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(revision)))

	return state.WithPolicyRevision(digest)
}
