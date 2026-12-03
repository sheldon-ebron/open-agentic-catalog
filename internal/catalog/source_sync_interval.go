package catalog

import (
	"encoding/json"
	"errors"
	"time"
	"unicode/utf8"
)

// SourceSyncInterval represents an explicit federation maintenance interval.
// In an optional source field zero denotes inheritance and is omitted from JSON.
type SourceSyncInterval time.Duration

func (i SourceSyncInterval) Valid() bool {
	return time.Duration(i) >= time.Minute && time.Duration(i) <= 24*time.Hour
}

func (i SourceSyncInterval) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(i).String())
}

func (i *SourceSyncInterval) UnmarshalJSON(raw []byte) error {
	var text string
	if err := json.Unmarshal(raw, &text); err != nil || utf8.RuneCountInString(text) < 2 || utf8.RuneCountInString(text) > 64 {
		return errors.New("interval must be a duration string")
	}
	parsed, err := time.ParseDuration(text)
	if err != nil {
		return errors.New("interval must be a duration string")
	}
	interval := SourceSyncInterval(parsed)
	if !interval.Valid() {
		return errors.New("automatic source interval must be between one minute and twenty-four hours")
	}
	*i = interval
	return nil
}
