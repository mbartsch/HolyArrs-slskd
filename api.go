package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
)

type api struct {
	base, header, credential string
	client                   *http.Client
}

type statusError int

func (e statusError) Error() string { return fmt.Sprintf("server returned HTTP %d", e) }

func (a api) call(ctx context.Context, method, path string, input, output any) (int, error) {
	var body []byte
	var err error
	if input != nil {
		body, err = json.Marshal(input)
		if err != nil {
			return 0, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, a.base+path, bytes.NewReader(body))
	if err != nil {
		return 0, fmt.Errorf("could not create API request")
	}
	req.Header.Set(a.header, a.credential)
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.client.Do(req)
	// Do not return transport errors or response bodies: either can expose addresses or keys.
	if err != nil {
		return 0, fmt.Errorf("API request failed; check connection and host approval")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, statusError(resp.StatusCode)
	}
	if resp.StatusCode == http.StatusNoContent || output == nil {
		return resp.StatusCode, nil
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, (16<<20)+1))
	if err != nil || len(b) > 16<<20 {
		return resp.StatusCode, fmt.Errorf("API response unreadable or too large")
	}
	if err := json.Unmarshal(b, output); err != nil {
		return resp.StatusCode, fmt.Errorf("API returned invalid JSON")
	}
	return resp.StatusCode, nil
}
