package store

import (
	"context"
	"testing"
)

func TestRetentionRejectsUnboundedSettingsBeforeDatabaseAccess(t *testing.T) {
	s := &Store{}
	for _, setting := range [][2]int{{0, 1}, {-1, 1}, {3651, 1}, {30, 0}, {30, -1}, {30, 1001}} {
		for _, dry := range []bool{false, true} {
			if _, err := s.PurgeDelivered(context.Background(), setting[0], setting[1], dry); err == nil {
				t.Fatalf("accepted days=%d limit=%d dry=%t", setting[0], setting[1], dry)
			}
		}
	}
}
