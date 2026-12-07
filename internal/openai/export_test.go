package openai

import (
	"net/http"

	"goodkind.io/pr-review-agent/internal/clock"
	"goodkind.io/pr-review-agent/internal/config"
)

func NewClientAt(cfg config.Config, httpClient *http.Client, now clock.Clock) *Client {
	client := NewClient(cfg, httpClient)
	client.now = now

	return client
}
