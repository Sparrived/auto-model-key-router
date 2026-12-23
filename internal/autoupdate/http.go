package autoupdate

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
)

// Serve is mounted only behind the corresponding channel's existing authorization.
func (c *Controller) Serve(name, base string, w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	action := strings.TrimPrefix(r.URL.Path, base)
	var err error
	code := 200
	switch {
	case r.URL.RawQuery != "" || r.URL.ForceQuery:
		err = ErrInvalid
	case action == "" && r.Method == http.MethodGet:
		if r.ContentLength != 0 {
			err = ErrInvalid
		}
	case action == "" && r.Method == http.MethodPut:
		var in struct {
			Policy   *Policy `json:"policy"`
			Revision *int64  `json:"revision"`
		}
		data, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
		d := json.NewDecoder(bytes.NewReader(data))
		d.DisallowUnknownFields()
		if e != nil || d.Decode(&in) != nil || d.Decode(new(any)) != io.EOF || in.Policy == nil || in.Revision == nil || !strictKeys(data) {
			err = ErrInvalid
		} else {
			err = c.Save(name, *in.Revision, *in.Policy)
		}
	case r.Method == http.MethodPost && (action == "/check" || action == "/install" || action == "/clear" || action == "/rollback" && name == "worker"):
		if r.ContentLength != 0 {
			err = ErrInvalid
		} else {
			err = c.Submit(name, action[1:])
			code = http.StatusAccepted
		}
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if err != nil {
		code = 422
		if errors.Is(err, ErrBusy) {
			code = 409
		} else if errors.Is(err, ErrStorage) {
			code = 503
		}
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]string{"detail": err.Error()})
		return
	}
	state := c.Status(name)
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(state)
}

// encoding/json accepts duplicate keys, folded names and null booleans. All
// three are ambiguous for an operation which grants unattended installation.
func strictKeys(data []byte) bool {
	d := json.NewDecoder(bytes.NewReader(data))
	seen := map[string]bool{}
	for {
		v, e := d.Token()
		if e == io.EOF {
			return true
		}
		if e != nil || v == nil {
			return false
		}
		if v == json.Delim('{') || v == json.Delim('}') {
			continue
		}
		k, ok := v.(string)
		if !ok || seen[k] {
			return false
		}
		seen[k] = true
		switch k {
		case "policy":
			continue
		case "revision", "mode", "interval_minutes", "window_start", "window_end", "timezone", "defer_until", "locked", "exclusive_worker":
		default:
			return false
		}
		if val, e := d.Token(); e != nil || val == nil {
			return false
		}
	}
}
