package markdown

import (
	"testing"
	"time"
)

func TestParseMetaDates(t *testing.T) {
	created, updated := parseMetaDates(&importMeta{Date: "2024-01-02 08:30:00", Updated: "2024-01-01"})
	if want := time.Date(2024, 1, 2, 8, 30, 0, 0, time.Local); !created.Equal(want) {
		t.Fatalf("zone-less date should be local time: got %v, want %v", created, want)
	}
	if !updated.Equal(created) {
		t.Fatalf("updated earlier than date should clamp to date: got %v", updated)
	}

	created, updated = parseMetaDates(&importMeta{Date: "2024-01-02T08:30:00+09:00", Updated: "bogus"})
	if want := time.Date(2024, 1, 1, 23, 30, 0, 0, time.UTC); !created.Equal(want) {
		t.Fatalf("explicit offset must be kept: got %v, want %v", created, want)
	}
	if !updated.Equal(created) {
		t.Fatalf("unparsable updated should fall back to date: got %v", updated)
	}
}
