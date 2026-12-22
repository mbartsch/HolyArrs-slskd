package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

type api struct {
	base, header, credential string
	client                   *http.Client
	skew                     *atomic.Int64 // how far the server's clock is ahead, from its last answer
}

// now is the current time on the server's clock, to compare with times it reports.
func (a api) now() time.Time { return time.Now().Add(time.Duration(a.skew.Load())) }

type statusError int

func (e statusError) Error() string { return fmt.Sprintf("server returned HTTP %d", e) }

func (a api) call(ctx context.Context, method, path string, input, output any) (status int, callErr error) {
	started := time.Now()
	defer func() {
		if callErr != nil {
			server := "slskd"
			if a.header == "Authorization" {
				server = "HolyArrs"
			}
			detail := ""
			const batches = "/api/v0/transfers/downloads/batches/"
			if id, ok := strings.CutPrefix(path, batches); server == "slskd" && ok && uuidPattern.MatchString(id) {
				// HolyArrs masks UUIDs as long tokens; separate the non-secret batch ID groups.
				detail = fmt.Sprintf(" batch_id_parts=%q", strings.ReplaceAll(id, "-", " "))
				path = batches + "{batch_id}"
			}
			log.Printf("%s API failed: method=%s path=%q%s status=%d elapsed=%s error=%v", server, method, path, detail, status, time.Since(started).Round(time.Millisecond), callErr)
		}
	}()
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
		if ctx.Err() != nil {
			return 0, fmt.Errorf("API request failed: %w", ctx.Err())
		}
		var timeout net.Error
		if errors.As(err, &timeout) && timeout.Timeout() {
			return 0, fmt.Errorf("API request timed out")
		}
		if strings.Contains(strings.ToLower(err.Error()), "permission denied") {
			return 0, fmt.Errorf("API connection denied; allow the slskd host and port in HolyArrs plugin server access settings")
		}
		return 0, fmt.Errorf("API request failed; check connection and host approval")
	}
	defer resp.Body.Close()
	if date, err := http.ParseTime(resp.Header.Get("Date")); err == nil {
		a.skew.Store(int64(time.Until(date)))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if a.header == "X-API-Key" && method == "POST" && path == "/api/v0/transfers/downloads/batches" && resp.StatusCode == http.StatusNotFound {
			return resp.StatusCode, fmt.Errorf("%w: Soulseek peer is offline or blocked by slskd; batch was not created", statusError(resp.StatusCode))
		}
		if a.header == "X-API-Key" && method == "GET" && strings.HasPrefix(path, "/api/v0/transfers/downloads/batches/") && resp.StatusCode == http.StatusNotFound {
			return resp.StatusCode, fmt.Errorf("%w: batch does not exist in slskd (not created yet or history was cleared)", statusError(resp.StatusCode))
		}
		if a.header == "X-API-Key" && resp.StatusCode == http.StatusUnauthorized {
			return resp.StatusCode, fmt.Errorf("%w: slskd refused the API key; check the key and slskd authentication settings", statusError(resp.StatusCode))
		}
		if a.header == "X-API-Key" && resp.StatusCode == http.StatusForbidden {
			// HolyArrs stops repeating a removal whose error says "unsupported", and asks the user.
			if method == "DELETE" && strings.HasPrefix(path, "/api/v0/files/downloads/") {
				return resp.StatusCode, fmt.Errorf("%w: slskd denied file deletion; it is unsupported until you enable remote_file_management (SLSKD_REMOTE_FILE_MANAGEMENT=true)", statusError(resp.StatusCode))
			}
			return resp.StatusCode, fmt.Errorf("%w: slskd denied the request; the API key needs the readwrite role", statusError(resp.StatusCode))
		}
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
