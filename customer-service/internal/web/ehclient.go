// Package web is the server-rendered UI for the customer-service
// (CONTRACT.md §A.4, D-010). This file holds EHClient, the HTTP client used
// to talk to the event-handler's read/publish API (CONTRACT.md §B.2).
package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

// EventRow is one row of the event-handler's history list
// (CONTRACT.md §B.2 GET /api/events).
type EventRow struct {
	ID             string    `json:"id"`
	CustomerID     string    `json:"customer_id"`
	EventType      string    `json:"event_type"`
	Status         string    `json:"status"`
	CreatedAt      time.Time `json:"created_at"`
	AttemptCount   int       `json:"attempt_count"`
	LastStatusCode int       `json:"last_status_code"`
	LastError      string    `json:"last_error"`
}

// EventAttempt is one delivery attempt on an event
// (CONTRACT.md §B.2 GET /api/events/{id}).
type EventAttempt struct {
	AttemptNo       int       `json:"attempt_no"`
	Success         bool      `json:"success"`
	StatusCode      int       `json:"status_code"`
	ResponseSnippet string    `json:"response_snippet"`
	Error           string    `json:"error"`
	At              time.Time `json:"at"`
}

// EventDetail is the event-handler's drill-down response
// (CONTRACT.md §B.2 GET /api/events/{id}).
type EventDetail struct {
	Event struct {
		ID         string    `json:"id"`
		CustomerID string    `json:"customer_id"`
		EventType  string    `json:"event_type"`
		Status     string    `json:"status"`
		CreatedAt  time.Time `json:"created_at"`
		UpdatedAt  time.Time `json:"updated_at"`
	} `json:"event"`
	Attempts          []EventAttempt `json:"attempts"`
	OutstandingReason string         `json:"outstanding_reason"`
}

// eventsListResponse is the wire shape of GET /api/events.
type eventsListResponse struct {
	Events []EventRow `json:"events"`
}

// publishRequest is the wire shape of the POST /publish body.
type publishRequest struct {
	CustomerID     string `json:"customer_id"`
	EventType      string `json:"event_type"`
	Payload        any    `json:"payload"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}

// publishResponse is the wire shape of the POST /publish response.
type publishResponse struct {
	EventID string `json:"event_id"`
	Deduped bool   `json:"deduped"`
}

// EHClient is a thin HTTP client over the event-handler's read/publish API
// (CONTRACT.md §B.2), rooted at EVENT_HANDLER_URL.
type EHClient struct {
	baseURL string
	client  *http.Client
}

// NewEHClient constructs an EHClient rooted at baseURL (CONTRACT.md §A.5
// EVENT_HANDLER_URL). A nil httpClient defaults to a client with a bounded
// timeout so a hung event-handler cannot wedge the UI indefinitely.
func NewEHClient(baseURL string, httpClient *http.Client) *EHClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second}
	}
	return &EHClient{baseURL: baseURL, client: httpClient}
}

// ListEvents fetches a customer's event history, newest first
// (CONTRACT.md §B.2 GET /api/events?customer=<id>).
func (c *EHClient) ListEvents(ctx context.Context, customerID string) ([]EventRow, error) {
	u := c.baseURL + "/api/events?customer=" + url.QueryEscape(customerID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("event-handler GET /api/events: status %d", resp.StatusCode)
	}

	var out eventsListResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out.Events, nil
}

// GetEvent fetches one event's drill-down detail (CONTRACT.md §B.2
// GET /api/events/{id}).
func (c *EHClient) GetEvent(ctx context.Context, id string) (*EventDetail, error) {
	u := c.baseURL + "/api/events/" + url.PathEscape(id)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("event-handler GET /api/events/%s: status %d", id, resp.StatusCode)
	}

	var out EventDetail
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Publish forwards a demo publish request to the event-handler
// (CONTRACT.md §B.2 POST /publish), with the session's customerID and a
// raw JSON payload string supplied by the UI form.
func (c *EHClient) Publish(ctx context.Context, customerID, eventType string, payload json.RawMessage) error {
	body := publishRequest{
		CustomerID: customerID,
		EventType:  eventType,
		Payload:    payload,
	}
	buf, err := json.Marshal(body)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/publish", bytes.NewReader(buf))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("event-handler POST /publish: status %d", resp.StatusCode)
	}

	var out publishResponse
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return nil
}
