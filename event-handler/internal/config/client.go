package config

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
)

// Client pulls customer config from customer-service and keeps a local
// Snapshot up to date (CONTRACT.md §A.3, §B.3 "Config refresh"). It is safe
// for concurrent use: all mutation of shared state goes through Snapshot's
// own locking.
type Client struct {
	baseURL    string
	httpClient *http.Client
	snapshot   *Snapshot
}

// NewClient builds a Client against baseURL (CUSTOMER_SERVICE_URL) using the
// given *http.Client for requests and snapshot as the local last-good store.
// httpClient must be non-nil; snapshot must be non-nil (typically created via
// NewSnapshot).
func NewClient(baseURL string, httpClient *http.Client, snapshot *Snapshot) *Client {
	return &Client{
		baseURL:    baseURL,
		httpClient: httpClient,
		snapshot:   snapshot,
	}
}

// Snapshot returns the Client's underlying Snapshot, for delivery-time
// lookups (D-009).
func (c *Client) Snapshot() *Snapshot {
	return c.snapshot
}

// Refresh fetches the full config from GET {baseURL}/api/config and, on
// success, replaces the local snapshot. On ANY error (request build,
// transport, non-2xx status, decode) it returns the error and leaves the
// previously held snapshot untouched — the last-good snapshot is never
// cleared by a failed refresh (CONTRACT.md §B.3).
func (c *Client) Refresh(ctx context.Context) error {
	url := c.baseURL + "/api/config"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("config: build refresh request: %w", err)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("config: refresh request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("config: refresh got status %d", resp.StatusCode)
	}

	var cfg ConfigResponse
	if err := json.NewDecoder(resp.Body).Decode(&cfg); err != nil {
		return fmt.Errorf("config: decode refresh response: %w", err)
	}

	c.snapshot.Replace(cfg)
	return nil
}

// disableRequest is the POST body for the disable endpoint (CONTRACT.md
// §A.3).
type disableRequest struct {
	Reason string `json:"reason"`
}

// Disable marks (customerID, eventType) disabled: it POSTs
// {baseURL}/api/endpoints/{customerID}/{eventType}/disable with
// {"reason":reason} AND immediately marks the local snapshot's deliver=false
// via Snapshot.DisableLocal, regardless of whether the POST succeeds. If the
// POST fails (transport error or non-2xx), Disable returns that error, but
// the local mark has already been applied — the caller need not retry the
// local half.
func (c *Client) Disable(ctx context.Context, customerID, eventType, reason string) error {
	// Apply the local mark first so it lands even if request construction
	// or the network call fails below.
	c.snapshot.DisableLocal(customerID, eventType, reason)

	body, err := json.Marshal(disableRequest{Reason: reason})
	if err != nil {
		return fmt.Errorf("config: encode disable request: %w", err)
	}

	url := fmt.Sprintf("%s/api/endpoints/%s/%s/disable", c.baseURL, customerID, eventType)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("config: build disable request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("config: disable request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("config: disable got status %d", resp.StatusCode)
	}
	return nil
}
