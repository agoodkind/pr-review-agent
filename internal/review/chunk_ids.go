package review

func removeChunkID(pending []string, id string) []string {
	remaining := make([]string, 0, len(pending))
	for _, item := range pending {
		if item == id {
			continue
		}

		remaining = append(remaining, item)
	}

	return remaining
}
