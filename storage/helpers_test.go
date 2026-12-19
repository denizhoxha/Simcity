package storage_test

import (
	"encoding/json"
	"testing"
)

// jsonUnmarshal is a test helper that fails the test on error.
func jsonUnmarshal(t *testing.T, data []byte, v any) {
	t.Helper()
	if err := json.Unmarshal(data, v); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
}
