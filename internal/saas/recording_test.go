package saas

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestRecordingDirectUpload(t *testing.T) {
	step := 0
	client := Client{BaseURL: "https://example.com", Token: "device", HTTP: &http.Client{Transport: testTransport(func(req *http.Request) (*http.Response, error) {
		step++
		body, _ := io.ReadAll(req.Body)
		result := ""
		if step == 2 {
			if req.Method != "PUT" || req.URL.Host != "www.googleapis.com" || req.Header.Get("Authorization") != "" || len(body) != 76 {
				t.Fatal("invalid direct upload")
			}
		} else {
			if req.Header.Get("Authorization") != "Bearer device" || req.URL.Path != "/api/device/recording" {
				t.Fatal("invalid backend request")
			}
			result = `{"uploadUrl":"https://www.googleapis.com/upload/drive/v3/files?upload_id=test"}`
			if step == 3 {
				if !strings.Contains(string(body), `"verify":true`) {
					t.Fatal("missing verification")
				}
				result = `{"verified":true}`
			}
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(result))}, nil
	})}}
	if err := client.ArchiveRecording(t.Context(), Recording{DurationMS: 1}, strings.NewReader(strings.Repeat("a", 76))); err != nil || step != 3 {
		t.Fatalf("step %d: %v", step, err)
	}
}
