package saas

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

type Recording struct {
	MeetingID  string `json:"meetingId"`
	DurationMS int64  `json:"durationMs"`
	Checksum   string `json:"checksum"`
	Verify     bool   `json:"verify"`
}

func (c *Client) ArchiveRecording(ctx context.Context, audio Recording, data io.Reader) error {
	var session struct {
		UploadURL string
		Verified  bool
	}
	const path = "/api/device/recording"
	if _, err := c.request(ctx, http.MethodPost, path, audio, &session, true); err != nil {
		return err
	}
	if session.Verified {
		return nil
	}
	if audio.Verify {
		return errors.New("Drive recording not verified")
	}
	u, err := url.Parse(session.UploadURL)
	if err != nil || u.Scheme != "https" || u.Host != "www.googleapis.com" || u.User != nil || u.Path != "/upload/drive/v3/files" {
		return errors.New("invalid Drive upload destination")
	}
	client := http.Client{Timeout: 2 * time.Hour, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if c.HTTP != nil {
		client.Transport = c.HTTP.Transport
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, session.UploadURL, data)
	if err != nil {
		return errors.New("invalid Drive session")
	}
	req.ContentLength = 44 + 32*audio.DurationMS
	req.Header.Set("Content-Type", "audio/wav")
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("Drive transfer interrupted")
	}
	resp.Body.Close()
	if resp.StatusCode != 200 && resp.StatusCode != 201 {
		return fmt.Errorf("Drive upload status %d", resp.StatusCode)
	}
	audio.Verify = true
	if _, err = c.request(ctx, http.MethodPost, path, audio, &session, true); err != nil {
		return err
	}
	if !session.Verified {
		return errors.New("Drive recording not verified")
	}
	return nil
}
