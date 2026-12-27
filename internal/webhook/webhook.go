// Package webhook delivers one best-effort job notification without following redirects.
package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"time"

	"switchboard/internal/config"
	"switchboard/internal/jobs"
)

func signature(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func VerifySignature(secret string, body []byte, header string) bool {
	return secret != "" && hmac.Equal([]byte(signature(secret, body)), []byte(header))
}

func Send(w config.Webhook, secret, kind string, r jobs.Record) error {
	event := r.State
	switch event {
	case "ok":
		event = "finished"
	case "failed", "needs_input":
	default:
		return nil
	}
	if w.URL == "" || len(w.Events) > 0 && !slices.Contains(w.Events, event) {
		return nil
	}
	if err := w.Validate(); err != nil {
		return err
	}
	event = "job." + event
	body, err := json.Marshal(struct {
		Event string `json:"event"`
		Kind  string `json:"kind"`
		jobs.Record
	}{event, kind, r})
	if err != nil {
		return errors.New("invalid job record")
	}
	d, _ := time.ParseDuration(w.Timeout)
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.URL, bytes.NewReader(body))
	if err != nil {
		return errors.New("invalid request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Switchboard-Event", event)
	req.Header.Set("X-Switchboard-Timestamp", strconv.FormatInt(time.Now().Unix(), 10))
	if secret != "" {
		req.Header.Set("X-Switchboard-Signature-256", signature(secret, body))
	}
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return errors.New("timeout")
		}
		return errors.New("request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}
