package review

import "errors"

// errHeadMoved reports that the pull request moved off the commit this run
// read, so nothing more may be written about that commit.
var errHeadMoved = errors.New("the pull request head moved during the review")

// isChunkPanic reports whether a review failure came from a worker panic
// rather than from the model or the provider.
func isChunkPanic(err error) bool {
	return errors.Is(err, errHumanWorkerPanic)
}
