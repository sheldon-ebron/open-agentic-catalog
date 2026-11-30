package main

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
	"unicode/utf8"
)

func TestUpgradeFeedChangesValidatorButRetainsMemberIdentity(t *testing.T) {
	state := &fixtureState{mode: "initial"}
	request := httptest.NewRequestWithContext(t.Context(), "GET", "/upgrade/entries.json", nil)
	type member struct {
		Identifier string   `json:"identifier"`
		Version    string   `json:"version"`
		Tags       []string `json:"tags"`
	}
	read := func(status int) (string, member) {
		t.Helper()
		writer := httptest.NewRecorder()
		state.upgradeManifest(writer, request)
		if writer.Code != status {
			t.Fatalf("status %d, want %d", writer.Code, status)
		}
		var feed struct {
			Entries []member `json:"entries"`
		}
		if status == 304 {
			if writer.Body.Len() != 0 {
				t.Fatal("conditional response returned the feed body")
			}
			return writer.Header().Get("ETag"), member{}
		}
		if err := json.Unmarshal(writer.Body.Bytes(), &feed); err != nil || len(feed.Entries) != 1 {
			t.Fatal("invalid single-entry feed")
		}
		return writer.Header().Get("ETag"), feed.Entries[0]
	}
	oldTag, old := read(200)
	request.Header.Set("If-None-Match", oldTag)
	read(304)
	state.mode = "replacement"
	newTag, updated := read(200)
	if oldTag == "" || newTag == "" || newTag == oldTag || old.Identifier == "" || old.Identifier != updated.Identifier || old.Version != "1.0.0" || old.Version != updated.Version ||
		len(old.Tags) != 1 || old.Tags[0] != "before-upgrade" || len(updated.Tags) != 2 || updated.Tags[0] != "after-upgrade" || utf8.RuneCountInString(updated.Tags[1]) != 81 {
		t.Fatal("updated tag set, resource identity or validator is incorrect")
	}
	request.Header.Set("If-None-Match", newTag)
	read(304)
}
