package memory_test

import (
	"testing"

	"github.com/hop-/goi/internal/broker"
	"github.com/hop-/goi/internal/store/memory"
	"github.com/hop-/goi/internal/store/storetest"
)

// TestConformance runs the shared store suite (AC-8).
func TestConformance(t *testing.T) {
	storetest.Run(t, func(t *testing.T) broker.Store {
		s := memory.New()
		t.Cleanup(func() {
			if err := s.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
		})
		return s
	})
}
