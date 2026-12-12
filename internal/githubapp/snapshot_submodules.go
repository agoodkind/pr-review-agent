package githubapp

import (
	"bytes"
	"errors"
	"strings"

	gitconfig "github.com/go-git/go-git/v5/plumbing/format/config"
)

var errSubmoduleRepositoryMetadata = errors.New("invalid submodule repository metadata")

func parseSubmoduleURL(gitmodules []byte, filePath string) (string, error) {
	modules := gitconfig.New()

	err := gitconfig.NewDecoder(bytes.NewReader(gitmodules)).Decode(modules)
	if err != nil {
		return "", repositoryAccessError("decode submodule metadata", err)
	}

	for _, module := range modules.Section("submodule").Subsections {
		if module.Option("path") != filePath {
			continue
		}

		address := module.Option("url")
		if strings.TrimSpace(address) == "" || strings.ContainsAny(address, "\r\n\x00") {
			return "", errSubmoduleRepositoryMetadata
		}

		return "Submodule repository: " + address, nil
	}

	return "", nil
}
