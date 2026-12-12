package review_test

import "testing"

func rendered(t testing.TB) func(string, error) string {
	t.Helper()

	return func(body string, err error) string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}

		return body
	}
}
