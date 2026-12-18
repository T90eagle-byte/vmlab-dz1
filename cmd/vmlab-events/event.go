package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"io"
	"io/fs"
	"strings"
	"time"
	"unicode/utf8"
)

const payloadSize = 10 * 1024 * 1024

type evidence struct {
	Source string    `json:"source"`
	ID     string    `json:"event_id"`
	Time   time.Time `json:"timestamp"`
	Line   uint64    `json:"line"`
}

type event struct {
	evidence
	Attempt string `json:"attempt_id"`
	Type    string `json:"type"`
	Path    string `json:"path,omitempty"`
	SHA     string `json:"expected_sha256,omitempty"`
	Exit    *int   `json:"exit_code,omitempty"`
	HTTP    *int   `json:"http_code,omitempty"`
	TLS     *int   `json:"ssl_verify_result,omitempty"`
	Bytes   *int64 `json:"size_download,omitempty"`
	Point   string `json:"point,omitempty"`
}

func validID(s string) bool {
	return len(s) > 0 && len(s) <= 128 && !strings.ContainsFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' ||
			r >= '0' && r <= '9' || strings.ContainsRune("._:-", r))
	})
}

func validPath(s string) bool {
	return len(s) <= 512 && s != "." && fs.ValidPath(s) &&
		!strings.ContainsAny(s, "\\:\x00") && !strings.HasPrefix(s, "-")
}

func parseEvent(data []byte, line uint64) (event, string) {
	var e event
	if !utf8.Valid(data) || !json.Valid(data) {
		return e, "invalid_json"
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&e); err != nil {
		return e, "invalid_event"
	}
	if err := d.Decode(new(any)); err != io.EOF || !validID(e.ID) || !validID(e.Attempt) || e.Time.IsZero() {
		return e, "invalid_event"
	}
	e.Line = line
	e.Time = e.Time.UTC()
	noCurl := e.Exit == nil && e.HTTP == nil && e.TLS == nil && e.Bytes == nil
	switch e.Type {
	case "artifact_expected":
		if e.Source != "manifest" || !noCurl || e.Point != "" {
			return e, "invalid_event"
		}
		if !validPath(e.Path) {
			return e, "invalid_path"
		}
		if digest, err := hex.DecodeString(e.SHA); err != nil || len(digest) != 32 {
			return e, "invalid_event"
		}
		e.SHA = strings.ToLower(e.SHA)
	case "download_result":
		if e.Source != "curl" || e.Path != "" || e.SHA != "" || e.Point != "" ||
			e.Exit == nil || e.HTTP == nil || e.TLS == nil || e.Bytes == nil ||
			*e.Exit < 0 || *e.HTTP < 0 || *e.HTTP > 599 || *e.TLS < 0 || *e.Bytes < 0 {
			return e, "invalid_event"
		}
	case "capture_incomplete":
		if e.Source != "quality" || e.Path != "" || e.SHA != "" || !noCurl ||
			(e.Point != "left" && e.Point != "right") {
			return e, "invalid_event"
		}
	default:
		return e, "invalid_event"
	}
	return e, ""
}

func (e event) successfulDownload() bool {
	return e.Type == "download_result" && *e.Exit == 0 && *e.HTTP == 200 &&
		*e.TLS == 0 && *e.Bytes == payloadSize
}
