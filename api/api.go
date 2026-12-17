// Package api is Latch's public interface for programs that show approval
// requests to the owner and take the answer: a chat bridge, a phone app, a
// script. It holds the request types and a client for the admin socket.
//
// The admin socket is root-only (the peer must be uid 0) and never reachable
// by the agent. It speaks JSON over HTTP:
//
//	GET  /v1/requests?status=pending  requests waiting for approval, oldest first
//	GET  /v1/requests                 the most recent requests (up to 50), oldest first
//	GET  /v1/requests/{id}            one request
//	POST /v1/requests/{id}/approve    approve and start a pending request
//	POST /v1/requests/{id}/deny       deny a pending request
//
// The decide calls take an optional ?via=cli|telegram|auto (default cli) that is
// recorded with the decision and in the audit log. Other channels use cli or
// telegram until the list grows.
//
// Lists answer {"requests": [Request...]}; the others answer a Request. Errors
// answer {"error": "..."} with 400 (bad id), 404 (not found or expired), 409
// (not pending, or the resource is busy) or 403 (no verified peer). Unknown
// paths answer 404 and wrong methods 405. The /v1 prefix changes only with an
// incompatible change; fields may be added to a Request.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// Resource names what a request changes.
type Resource struct {
	Type string `json:"type"` // "container", "unit", later "file"
	Name string `json:"name"`
}

// Param is one named parameter of a request, shown to the owner. Never put a
// secret or file content in a Param: Params are returned by the admin API and
// the agent-facing status tools.
type Param struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// Result is what an execution produced. Every field must be safe to show the
// agent: fixed text, validated names, or host text that went through
// textsafe and redact.
type Result struct {
	Summary string   `json:"summary"`
	Details []string `json:"details,omitempty"`
}

// Status is the state of a request.
type Status string

const (
	StatusPending  Status = "pending"
	StatusApproved Status = "approved" // approved, about to run
	StatusRunning  Status = "running"
	StatusDone     Status = "done"
	StatusFailed   Status = "failed"
	StatusDenied   Status = "denied"
	StatusExpired  Status = "expired"
)

// Requester is who asked for a change (kernel-verified peer).
type Requester struct {
	UID uint32 `json:"uid"`
	PID int32  `json:"pid"`
}

// Request is a snapshot of one request. It is a copy; changing it changes
// nothing in the store.
type Request struct {
	ID            int64    `json:"id"`
	Action        string   `json:"action"`
	Resource      Resource `json:"resource"`
	Params        []Param  `json:"params"`
	Details       []string `json:"details"`
	NeedsApproval bool     `json:"needs_approval"`
	// RunsOnTimeout means the request runs at ExpiresAt unless denied.
	RunsOnTimeout bool      `json:"runs_on_timeout,omitempty"`
	Status        Status    `json:"status"`
	RequestedBy   Requester `json:"requested_by"`
	CreatedAt     time.Time `json:"created_at"`
	ExpiresAt     time.Time `json:"expires_at,omitzero"`
	DecidedAt     time.Time `json:"decided_at,omitzero"`
	DecidedBy     *uint32   `json:"decided_by,omitempty"`
	// DecidedVia is where the decision came from: ViaCLI or ViaTelegram for
	// the owner, ViaAuto for the bridge's automatic review.
	DecidedVia string    `json:"decided_via,omitempty"`
	StartedAt  time.Time `json:"started_at,omitzero"`
	FinishedAt time.Time `json:"finished_at,omitzero"`
	Result     *Result   `json:"result,omitempty"`
}

// Where an owner's decision came from.
const (
	ViaCLI      = "cli"
	ViaTelegram = "telegram"
	// ViaAuto marks an approval the chat bridge gave after its own review
	// judged the change safe. The owner did not decide it.
	ViaAuto = "auto"
)

// List is the body of the list endpoints.
type List struct {
	Requests []Request `json:"requests"`
}

// Error is the body of every error response.
type Error struct {
	Error string `json:"error"`
}

// Client talks to the admin socket.
type Client struct {
	http *http.Client
	// Via is sent with approvals and denials (ViaCLI when empty).
	Via string
}

// NewClient returns a Client for the admin socket at path.
func NewClient(path string) *Client {
	var d net.Dialer
	return &Client{http: &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return d.DialContext(ctx, "unix", path)
			},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// APIError is an error answer from the server.
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string { return e.Message }

// IsNotFound reports whether err is a "not found or expired" answer.
func IsNotFound(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == http.StatusNotFound
}

// Pending lists the requests waiting for approval.
func (c *Client) Pending(ctx context.Context) ([]Request, error) {
	var l List
	err := c.do(ctx, http.MethodGet, "/v1/requests?status=pending", &l)
	return l.Requests, err
}

// Recent lists the most recent requests.
func (c *Client) Recent(ctx context.Context) ([]Request, error) {
	var l List
	err := c.do(ctx, http.MethodGet, "/v1/requests", &l)
	return l.Requests, err
}

// Get returns one request.
func (c *Client) Get(ctx context.Context, id int64) (Request, error) {
	var r Request
	err := c.do(ctx, http.MethodGet, "/v1/requests/"+strconv.FormatInt(id, 10), &r)
	return r, err
}

// Approve approves a pending request.
func (c *Client) Approve(ctx context.Context, id int64) (Request, error) {
	return c.decide(ctx, id, "approve")
}

// Deny denies a pending request.
func (c *Client) Deny(ctx context.Context, id int64) (Request, error) {
	return c.decide(ctx, id, "deny")
}

// ApproveVia approves a pending request and records via as where the decision
// came from, instead of the client's own Via.
func (c *Client) ApproveVia(ctx context.Context, id int64, via string) (Request, error) {
	return c.decideVia(ctx, id, "approve", via)
}

func (c *Client) decide(ctx context.Context, id int64, verb string) (Request, error) {
	return c.decideVia(ctx, id, verb, c.Via)
}

func (c *Client) decideVia(ctx context.Context, id int64, verb, via string) (Request, error) {
	path := "/v1/requests/" + strconv.FormatInt(id, 10) + "/" + verb
	if via != "" {
		path += "?via=" + url.QueryEscape(via)
	}
	var r Request
	err := c.do(ctx, http.MethodPost, path, &r)
	return r, err
}

const maxResponse = 4 << 20

func (c *Client) do(ctx context.Context, method, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, "http://latch-admin"+path, nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		var ue interface{ Unwrap() error }
		if errors.As(err, &ue) {
			err = ue.Unwrap()
		}
		return err
	}
	defer resp.Body.Close()
	body := io.LimitReader(resp.Body, maxResponse)
	if resp.StatusCode != http.StatusOK {
		var e Error
		if json.NewDecoder(body).Decode(&e) != nil || e.Error == "" {
			e.Error = fmt.Sprintf("unexpected status %d", resp.StatusCode)
		}
		return &APIError{Status: resp.StatusCode, Message: e.Error}
	}
	if err := json.NewDecoder(body).Decode(out); err != nil {
		return errors.New("malformed response from the admin socket")
	}
	return nil
}
