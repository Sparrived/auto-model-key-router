// Package composeupdate provides the narrow, local AMKR → host transaction protocol.
package composeupdate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const socketPath = "/run/amkr-update/control.sock"

type Intent struct {
	ID      string `json:"id"`
	Version string `json:"version"`
	Scope   string `json:"scope"`
}

type Status struct {
	Intent
	Phase     string `json:"phase"`
	Reason    string `json:"reason"`
	Available bool   `json:"available"`
	MaxScope  string `json:"max_scope"`
	DryRun    bool   `json:"dry_run"`
}

var (
	ErrUnavailable = errors.New("仅可检查，需安装宿主助手")
	ErrRejected    = errors.New("宿主拒绝更新请求，请检查授权、任务阶段及在途请求")
	idRE           = regexp.MustCompile(`^[0-9a-f]{32}$`)
	versionRE      = regexp.MustCompile(`^(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})$`)
)

func patch(from, to string) bool {
	if !versionRE.MatchString(from) || !versionRE.MatchString(to) {
		return false
	}
	a, b := strings.Split(from, "."), strings.Split(to, ".")
	x, _ := strconv.Atoi(a[2])
	y, _ := strconv.Atoi(b[2])
	return a[0] == b[0] && a[1] == b[1] && y > x
}

func (i Intent) valid() bool {
	return idRE.MatchString(i.ID) && versionRE.MatchString(i.Version) && i.Scope == "patch"
}

// Require an exact canonical encoding. Unknown, duplicate and case-folded fields fail closed.
func decodeIntent(data []byte) (Intent, error) {
	var i Intent
	if json.Unmarshal(data, &i) != nil || !i.valid() {
		return Intent{}, ErrRejected
	}
	canonical, _ := json.Marshal(i)
	if !bytes.Equal(data, canonical) {
		return Intent{}, ErrRejected
	}
	return i, nil
}

// Client's zero value connects only to the administrator-installed local broker.
type Client struct{ socket string }

func (c Client) Status(ctx context.Context) (Status, error) {
	return c.request(ctx, "status", Intent{})
}
func (c Client) Prepare(ctx context.Context, i Intent) (Status, error) {
	return c.request(ctx, "prepare", i)
}
func (c Client) DryRun(ctx context.Context, i Intent) (Status, error) {
	return c.request(ctx, "dry-run", i)
}
func (c Client) Cancel(ctx context.Context, i Intent) (Status, error) {
	return c.request(ctx, "cancel", i)
}
func (c Client) Commit(ctx context.Context, i Intent) (Status, error) {
	return c.request(ctx, "commit", i)
}

func (c Client) request(ctx context.Context, action string, i Intent) (Status, error) {
	path := c.socket
	if path == "" {
		path = socketPath
	}
	var body []byte
	if action != "status" {
		if !i.valid() {
			return Status{}, ErrRejected
		}
		body, _ = json.Marshal(i)
	}
	tr := &http.Transport{DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: 2048, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return connect(ctx, path) }}
	client := http.Client{Transport: tr, Timeout: 12 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	r, err := http.NewRequestWithContext(ctx, "POST", "http://local/v1/"+action, bytes.NewReader(body))
	if err != nil {
		return Status{}, ErrUnavailable
	}
	r.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(r)
	if err != nil {
		return Status{}, ErrUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return Status{}, ErrRejected
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 2049))
	var s Status
	if err != nil || len(data) > 2048 || json.Unmarshal(data, &s) != nil || s.MaxScope != "patch" || s.Phase == "" || (action != "status" && s.Intent != i) {
		return Status{}, ErrUnavailable
	}
	return s, nil
}
