package sqlite_test

import (
	"context"
	"testing"

	"github.com/hop-/goi/internal/broker"
	"github.com/hop-/goi/internal/store/sqlite"
	"github.com/hop-/goi/internal/store/storetest"
)

// TestConformance runs the shared store suite (AC-16).
func TestConformance(t *testing.T) {
	storetest.Run(t, func(t *testing.T) broker.Store {
		s, err := sqlite.Open(context.Background(), t.TempDir(), sqlite.Options{})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		t.Cleanup(func() {
			if err := s.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
		})
		return s
	})
}
