package review

func metadataRecordFromSummary(summary Summary) metadataReviewRecord {
	return metadataReviewRecord{
		Head:              summary.Head,
		Revision:          summary.MetadataRevision,
		Findings:          summary.Metadata,
		Checkpoint:        summary.metadataCheckpoint,
		Omissions:         metadataOmissions(summary.Omissions),
		OmissionsAccepted: summary.OmissionsAccepted,
		DecisionReason:    summary.DecisionReason,
	}
}

func metadataOmissions(omissions []unreadHunk) []unreadHunk {
	var metadata []unreadHunk

	for _, omission := range omissions {
		if omission.Target != nil {
			metadata = append(metadata, omission)
		}
	}

	return metadata
}
