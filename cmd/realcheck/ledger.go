package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	dayForm     = "2006-01-02"
	restBetween = 20 * time.Hour
)

// callRecord is one call in the day's file.
type callRecord struct {
	No        int    `json:"number"`
	ID        string `json:"id"`
	Text      string `json:"text,omitempty"`
	Way       string `json:"way"` // "aegis" or "direct"
	Model     string `json:"model"`
	Field     string `json:"limit_field,omitempty"`
	Limit     int    `json:"answer_limit"`
	BodyBytes int    `json:"body_bytes"`
	Estimate  int    `json:"input_estimate"` // by AEGIS's rule
	Started   string `json:"started"`
	Ended     bool   `json:"ended"` // false: the program was cut off during the call

	Outcome *outcome   `json:"outcome,omitempty"`
	Aegis   *aegisLine `json:"aegis,omitempty"`

	// The provider call alone, without any waiting in AEGIS. Through AEGIS it is
	// time_ms minus wait_ms of its log, so about 1 ms of AEGIS's own work is in it.
	CallMs   float64  `json:"provider_call_ms"`
	ClientMs float64  `json:"seen_by_the_client_ms"` // with any waiting
	Ratio    *float64 `json:"real_input_divided_by_estimate,omitempty"`
	Findings []string `json:"findings,omitempty"`
}

// dayFile is one run. Its existence is what stops a second run on that day.
type dayFile struct {
	Provider   string       `json:"provider"`
	Day        string       `json:"day"` // local date
	Started    time.Time    `json:"started"`
	Ended      *time.Time   `json:"ended,omitempty"`
	Sent       int          `json:"calls_sent"` // counted before each call leaves
	Planned    []string     `json:"planned"`
	Complete   bool         `json:"nothing_is_missing"`
	Stopped    string       `json:"stopped_because,omitempty"`
	Limits     limits       `json:"limits_assumed"`
	LimitsFrom string       `json:"limits_from"`
	Settings   string       `json:"aegis_settings_file"`
	Hashes     hashes       `json:"sha256"`
	StartUp    any          `json:"aegis_start_up_log"`
	Calls      []callRecord `json:"calls"`
}

type hashes struct {
	Aegis    string `json:"aegis"`
	Settings string `json:"aegis_settings"`
	Same     bool   `json:"aegis_is_the_program_of_the_published_comparison"`
}

// store keeps the day files of all providers in one folder.
type store struct {
	folder string
	key    string // never written; every file is searched for it
}

func (s store) path(provider, day string) string {
	return filepath.Join(s.folder, day+"-"+provider+".json")
}

// earlier reads all runs of one provider, oldest at the start. A file that
// cannot be read is an error: it could hide a run of today.
func (s store) earlier(provider string) ([]dayFile, error) {
	paths, err := filepath.Glob(filepath.Join(s.folder, "*-"+provider+".json"))
	if err != nil {
		return nil, err
	}
	slices.Sort(paths)
	var list []dayFile
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		var d dayFile
		if err := json.Unmarshal(data, &d); err != nil || d.Started.IsZero() {
			return nil, fmt.Errorf("%s cannot be read, so it is not clear whether there was a run today", path)
		}
		list = append(list, d)
	}
	slices.SortFunc(list, func(a, b dayFile) int { return a.Started.Compare(b.Started) })
	return list, nil
}

// mayRun allows one run a day for each provider.
func mayRun(earlier []dayFile, now time.Time) error {
	for _, d := range earlier {
		if d.Day == now.Format(dayForm) || now.Sub(d.Started) < restBetween {
			return fmt.Errorf("%s had a run on %s at %s; the next one may start on another day, at least %s later",
				d.Provider, d.Day, d.Started.Local().Format("15:04"), restBetween)
		}
	}
	return nil
}

// useful tells whether a call has told us something. The others may be sent on
// a later day: those cut off, refused for a limit or a key, or lost.
func useful(r callRecord) bool {
	if !r.Ended || r.Outcome == nil || r.Outcome.ErrorInside && r.ID != idUnknownModel {
		return false
	}
	switch s := r.Outcome.Status; s {
	case 401, 402, 403, 408, 429:
		return false
	default:
		return s >= 200 && s < 500
	}
}

// missing lists the calls that no earlier run has answered. The result of a tool
// call needs the model's own call, which is never saved. So if only the result is
// missing, the call before it is sent again.
func missing(plan []call, earlier []dayFile) []call {
	done := map[string]bool{}
	for _, d := range earlier {
		for _, r := range d.Calls {
			done[r.ID] = done[r.ID] || useful(r)
		}
	}
	return slices.DeleteFunc(slices.Clone(plan), func(c call) bool {
		if c.ID == idTools {
			return done[idTools] && done[idToolResult]
		}
		return done[c.ID]
	})
}

// create makes the day's file. O_EXCL makes this fail if the file is there, so
// two programs started together cannot both go on.
func (s store) create(d *dayFile) error {
	if err := os.MkdirAll(s.folder, 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(s.path(d.Provider, d.Day), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if errors.Is(err, os.ErrExist) {
		return fmt.Errorf("%s had a run today already", d.Provider)
	}
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return s.save(d)
}

// save writes a second file and then swaps it in, so that the day's file is
// never half written.
func (s store) save(d *dayFile) error {
	data, err := json.MarshalIndent(d, "", " ")
	if err != nil {
		return err
	}
	if holds(data, s.key) {
		return errors.New("the key was found in the result, so it was not saved")
	}
	path := s.path(d.Provider, d.Day)
	f, err := os.Create(path + ".tmp")
	if err != nil {
		return err
	}
	_, err = f.Write(append(data, '\n'))
	// Sync waits until the disk has it, so the count survives a power cut.
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

// holds searches for the key, also as JSON would write it.
func holds(data []byte, key string) bool {
	if key == "" {
		return false
	}
	return bytes.Contains(data, []byte(key)) || bytes.Contains(data, bytes.Trim(encode(key), `"`))
}

func names(calls []call) []string {
	var list []string
	for _, c := range calls {
		list = append(list, c.ID)
	}
	return list
}

func dates(earlier []dayFile) string {
	var list []string
	for _, d := range earlier {
		list = append(list, d.Day)
	}
	return strings.Join(list, ", ")
}
