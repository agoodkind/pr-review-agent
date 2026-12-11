package review

import (
	"slices"
	"testing"
)

func TestRemoveChunkIDDropsOnlyTheNamedID(t *testing.T) {
	remaining := removeChunkID([]string{"first", "second", "third"}, "second")
	want := []string{"first", "third"}
	if !slices.Equal(remaining, want) {
		t.Fatalf("removeChunkID = %v, want %v", remaining, want)
	}
}
