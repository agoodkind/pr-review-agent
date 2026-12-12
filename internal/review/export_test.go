package review

import "time"

// SetPublicationTimeoutForTest overrides the publication write budget in tests.
func (service *Service) SetPublicationTimeoutForTest(timeout time.Duration) {
	service.publicationTimeout = timeout
}
