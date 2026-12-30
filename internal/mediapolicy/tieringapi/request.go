// Package tieringapi shares the Auto-move wire contract between the dashboard
// relay and the worker without linking the worker into the dashboard.
package tieringapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"time"
)

type Settings struct {
	Enabled      bool   `json:"enabled"`
	StartBelowGB int64  `json:"startBelowGB"`
	StopAtGB     int64  `json:"stopAtGB"`
	IdleDays     int    `json:"idleDays"`
	UnplayedDays int    `json:"unplayedDays"`
	Start        string `json:"start"`
	End          string `json:"end"`
}

func DefaultSettings() Settings {
	return Settings{StartBelowGB: 200, StopAtGB: 300, IdleDays: 14, UnplayedDays: 30, Start: "01:00", End: "06:00"}
}

func (s Settings) Valid() bool {
	clock := func(v string) bool { _, err := time.Parse("15:04", v); return len(v) == 5 && err == nil }
	return s.StartBelowGB >= 1 && s.StopAtGB > s.StartBelowGB && s.StopAtGB <= 100000 &&
		s.IdleDays >= 1 && s.IdleDays <= 3650 && s.UnplayedDays >= 1 && s.UnplayedDays <= 3650 && clock(s.Start) && clock(s.End)
}

type Request struct {
	Settings
	Kind        string
	ID          int
	Keep        bool
	RequestedBy string
}

// Decode requires every field exactly once, including explicit false values.
// Only the service accepts requestedBy. The relay supplies it from the session.
func Decode(path string, body []byte, service bool) (Request, error) {
	var r Request
	bad := errors.New("Invalid request")
	fields := map[string]any{}
	switch path {
	case "tiering/settings":
		fields = map[string]any{"enabled": &r.Enabled, "startBelowGB": &r.StartBelowGB, "stopAtGB": &r.StopAtGB, "idleDays": &r.IdleDays, "unplayedDays": &r.UnplayedDays, "start": &r.Start, "end": &r.End}
	case "tiering/keep", "tiering/move":
		fields["kind"], fields["id"] = &r.Kind, &r.ID
		if path == "tiering/keep" {
			fields["keep"] = &r.Keep
		}
	case "tiering/run", "tiering/stop", "tiering/dismiss":
	default:
		return r, bad
	}
	if service {
		fields["requestedBy"] = &r.RequestedBy
	}
	d := json.NewDecoder(bytes.NewReader(body))
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') || len(body) > 4096 {
		return r, bad
	}
	for d.More() {
		tok, err := d.Token()
		k, ok := tok.(string)
		dst := fields[k]
		var v json.RawMessage
		if err != nil || !ok || dst == nil || d.Decode(&v) != nil || string(v) == "null" || json.Unmarshal(v, dst) != nil {
			return r, bad
		}
		delete(fields, k)
	}
	delete(fields, "requestedBy")
	if tok, err := d.Token(); err != nil || tok != json.Delim('}') || d.Decode(new(any)) != io.EOF || len(fields) != 0 || len(r.RequestedBy) > 200 {
		return r, bad
	}
	switch path {
	case "tiering/settings":
		if !r.Valid() {
			return r, errors.New("Check limits and times")
		}
	case "tiering/keep", "tiering/move":
		if r.ID < 1 || (r.Kind != "radarr" && r.Kind != "sonarr") {
			return r, errors.New("Invalid title")
		}
	}
	return r, nil
}
