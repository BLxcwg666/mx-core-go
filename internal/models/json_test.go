package models

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestModelJSONNullableModified(t *testing.T) {
	created := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)

	cases := []struct {
		name    string
		updated time.Time
		want    string
	}{
		{"null updated_at", time.Time{}, `"modified":null`},
		{"never edited", created, `"modified":null`},
		{"edited", created.Add(time.Hour), `"modified":"2024-01-02T04:04:05Z"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cat := CategoryModel{Base: Base{ID: "c1", CreatedAt: created, UpdatedAt: tc.updated}, Name: "n", Slug: "s"}
			wrapped := struct {
				Category *CategoryModel `json:"category"`
				Topic    TopicModel     `json:"topic"`
			}{&cat, TopicModel{Base: cat.Base, Name: "t"}}

			raw, err := json.Marshal(wrapped)
			if err != nil {
				t.Fatal(err)
			}
			out := string(raw)
			if strings.Count(out, tc.want) != 2 {
				t.Fatalf("want %s for both models, got %s", tc.want, out)
			}
			if strings.Count(out, `"modified"`) != 2 || strings.Contains(out, "0001-01-01") {
				t.Fatalf("duplicate or zero modified: %s", out)
			}
			if !strings.Contains(out, `"created":"2024-01-02T03:04:05Z"`) || !strings.Contains(out, `"slug":"s"`) {
				t.Fatalf("model fields missing: %s", out)
			}
		})
	}
}
