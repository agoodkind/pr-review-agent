package diff

import "goodkind.io/pr-review-agent/internal/reviewrules"

// ShouldAutoSkipFile reports whether configured deterministic detectors or path
// rules exclude the file content from direct review.
//
// Example:
//
//	skip, reason := ShouldAutoSkipFile("go.sum", isBinary, isSubmodule, content, attrs, policy)
//	if skip {
//		fmt.Println(reason)
//	}
func ShouldAutoSkipFile(
	filePath string,
	isBinary bool,
	isSubmodule bool,
	content string,
	attributes map[string]string,
	policy reviewrules.Policy,
) (bool, string) {
	return evaluateManifestAutoSkip(filePath, isBinary, isSubmodule, content, attributes, policy)
}
