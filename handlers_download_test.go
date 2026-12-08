package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"
	"unsafe"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
)

func TestPrepareMediaDownloadUnencryptedChannelMedia(t *testing.T) {
	rawImage := []byte("\xff\xd8\xff\xe0\x00\x10JFIFchannel-unencrypted-image-bytes")
	sum := sha256.Sum256(rawImage)
	shaB64 := base64.StdEncoding.EncodeToString(sum[:])

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(rawImage)
	}))
	defer ts.Close()

	cli := whatsmeow.NewClient(&store.Device{}, nil)
	cli.SetMediaHTTPClient(ts.Client())

	cases := []struct {
		name            string
		body            string
		wantDirectPath  string
		wantAllowNoHash bool
	}{
		{
			name:            "channel image with omitted MediaKey and FileEncSHA256",
			body:            `{"DirectPath":"/o1/v/t24/f2/img?ccb=9-4","FileSHA256":"` + shaB64 + `","Mimetype":"image/jpeg"}`,
			wantDirectPath:  "/o1/v/t24/f2/img?ccb=9-4",
			wantAllowNoHash: false,
		},
		{
			name:            "channel image with empty string MediaKey and FileEncSHA256",
			body:            `{"DirectPath":"/o1/v/t24/f2/img?ccb=9-4","MediaKey":"","FileEncSHA256":"","FileSHA256":"` + shaB64 + `","Mimetype":"image/jpeg"}`,
			wantDirectPath:  "/o1/v/t24/f2/img?ccb=9-4",
			wantAllowNoHash: false,
		},
		{
			name:            "channel image with duplicated FileSHA256 in FileEncSHA256 and empty MediaKey",
			body:            `{"DirectPath":"/o1/v/t24/f2/img?ccb=9-4","MediaKey":"","FileEncSHA256":"` + shaB64 + `","FileSHA256":"` + shaB64 + `","Mimetype":"image/jpeg"}`,
			wantDirectPath:  "/o1/v/t24/f2/img?ccb=9-4",
			wantAllowNoHash: false,
		},
		{
			name:            "channel image with Url only and no DirectPath",
			body:            `{"Url":"https://mmg.whatsapp.net/o1/v/t24/f2/img?ccb=9-4&oh=abc","MediaKey":"","FileEncSHA256":"","FileSHA256":"` + shaB64 + `","Mimetype":"image/jpeg"}`,
			wantDirectPath:  "/o1/v/t24/f2/img?ccb=9-4&oh=abc",
			wantAllowNoHash: false,
		},
		{
			name:            "channel image without FileSHA256 sets AllowNoHash",
			body:            `{"DirectPath":"/o1/v/t24/f2/img?ccb=9-4","MediaKey":"","FileEncSHA256":"","FileSHA256":"","Mimetype":"image/jpeg"}`,
			wantDirectPath:  "/o1/v/t24/f2/img?ccb=9-4",
			wantAllowNoHash: true,
		},
		{
			name:            "channel image with stale MediaKey and empty FileEncSHA256 clears MediaKey",
			body:            `{"DirectPath":"/o1/v/t24/f2/img?ccb=9-4","MediaKey":"` + shaB64 + `","FileEncSHA256":"","FileSHA256":"` + shaB64 + `","Mimetype":"image/jpeg"}`,
			wantDirectPath:  "/o1/v/t24/f2/img?ccb=9-4",
			wantAllowNoHash: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var req downloadMediaRequest
			if err := json.Unmarshal([]byte(tc.body), &req); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			spec, err := prepareMediaDownload(req, whatsmeow.MediaImage)
			if err != nil {
				t.Fatalf("prepareMediaDownload failed: %v", err)
			}
			if spec.DirectPath != tc.wantDirectPath {
				t.Fatalf("DirectPath = %q, want %q", spec.DirectPath, tc.wantDirectPath)
			}
			if spec.MediaKey != nil || spec.FileEncSHA256 != nil {
				t.Fatalf("expected nil MediaKey and FileEncSHA256 for unencrypted channel media, got key=%v enc=%v", spec.MediaKey, spec.FileEncSHA256)
			}
			if spec.AllowNoHash != tc.wantAllowNoHash {
				t.Fatalf("AllowNoHash = %v, want %v", spec.AllowNoHash, tc.wantAllowNoHash)
			}

			// Verify end-to-end against whatsmeow's actual DownloadAndDecrypt implementation.
			got, err := cli.DangerousInternals().DownloadAndDecrypt(
				context.Background(),
				ts.URL,
				spec.MediaKey,
				spec.MediaType,
				spec.FileEncSHA256,
				spec.FileSHA256,
			)
			if err != nil {
				t.Fatalf("whatsmeow DownloadAndDecrypt failed for normalized channel spec: %v", err)
			}
			if !bytes.Equal(got, rawImage) {
				t.Fatalf("downloaded bytes mismatch: got %d bytes, want %d", len(got), len(rawImage))
			}
		})
	}

	t.Run("tampered unencrypted channel image still fails SHA256 verification", func(t *testing.T) {
		wrongHash := make([]byte, 32)
		wrongHash[0] = 0xAA
		var req downloadMediaRequest
		body := `{"DirectPath":"/o1/v/t24/f2/img?ccb=9-4","MediaKey":"","FileEncSHA256":"","FileSHA256":"` + base64.StdEncoding.EncodeToString(wrongHash) + `"}`
		if err := json.Unmarshal([]byte(body), &req); err != nil {
			t.Fatal(err)
		}
		spec, err := prepareMediaDownload(req, whatsmeow.MediaImage)
		if err != nil {
			t.Fatal(err)
		}
		_, err = cli.DangerousInternals().DownloadAndDecrypt(
			context.Background(), ts.URL, spec.MediaKey, spec.MediaType, spec.FileEncSHA256, spec.FileSHA256,
		)
		if !errors.Is(err, whatsmeow.ErrInvalidUnencryptedMediaSHA256) {
			t.Fatalf("got %v, want ErrInvalidUnencryptedMediaSHA256", err)
		}
	})
}

func TestPrepareMediaDownloadEncryptedAndValidation(t *testing.T) {
	key := bytes.Repeat([]byte{0x11}, 32)
	enc := bytes.Repeat([]byte{0x22}, 32)
	sha := bytes.Repeat([]byte{0x33}, 32)

	t.Run("encrypted media preserves all keys and hashes", func(t *testing.T) {
		spec, err := prepareMediaDownload(downloadMediaRequest{
			DirectPath:    "/v/t62.7118-24/file.enc?ccb=11-4",
			MediaKey:      key,
			FileEncSHA256: enc,
			FileSHA256:    sha,
		}, whatsmeow.MediaVideo)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !bytes.Equal(spec.MediaKey, key) || !bytes.Equal(spec.FileEncSHA256, enc) || !bytes.Equal(spec.FileSHA256, sha) {
			t.Fatalf("encrypted fields modified: %+v", spec)
		}
		if spec.AllowNoHash {
			t.Fatal("encrypted media must not set AllowNoHash")
		}
	})

	t.Run("missing DirectPath and invalid Url returns ErrNoURLPresent", func(t *testing.T) {
		for _, badURL := range []string{"", "file:///etc/passwd", "https://mmg.whatsapp.net", "https://mmg.whatsapp.net/", "not-a-url"} {
			_, err := prepareMediaDownload(downloadMediaRequest{Url: badURL}, whatsmeow.MediaImage)
			if !errors.Is(err, whatsmeow.ErrNoURLPresent) {
				t.Errorf("url=%q: got %v, want ErrNoURLPresent", badURL, err)
			}
		}
	})

	t.Run("FileEncSHA256 without MediaKey and different FileSHA256 is rejected clearly", func(t *testing.T) {
		_, err := prepareMediaDownload(downloadMediaRequest{
			DirectPath:    "/v/t62.7118-24/file.enc?ccb=11-4",
			FileEncSHA256: enc,
			FileSHA256:    sha,
		}, whatsmeow.MediaImage)
		if err == nil || !strings.Contains(err.Error(), "MediaKey") {
			t.Fatalf("got %v, want MediaKey required error", err)
		}
	})
}

func TestDownloadMediaHandlerReturnsBase64DataURL(t *testing.T) {
	s := makeTestServer(t)
	raw := []byte("sample-media-payload")
	sum := sha256.Sum256(raw)

	var captured resolvedMediaDownload
	handler := s.downloadMediaHandler("image", whatsmeow.MediaImage, func(ctx context.Context, userID string, spec resolvedMediaDownload) ([]byte, error) {
		if userID != "dl-user" {
			t.Errorf("userID = %q, want dl-user", userID)
		}
		captured = spec
		return raw, nil
	})

	payload := `{"Url":"https://mmg.whatsapp.net/o1/v/t24/f2/img?ccb=9-4","MediaKey":"","FileEncSHA256":"","FileSHA256":"` + base64.StdEncoding.EncodeToString(sum[:]) + `","Mimetype":"image/jpeg"}`
	req := httptest.NewRequest(http.MethodPost, "/chat/downloadimage", strings.NewReader(payload))
	req = req.WithContext(context.WithValue(req.Context(), "userinfo", Values{m: map[string]string{"Id": "dl-user"}}))
	rec := httptest.NewRecorder()
	handler(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if captured.DirectPath != "/o1/v/t24/f2/img?ccb=9-4" || captured.MediaKey != nil || captured.FileEncSHA256 != nil {
		t.Fatalf("unexpected spec passed to downloader: %+v", captured)
	}

	var resp struct {
		Success bool `json:"success"`
		Data    struct {
			Mimetype string `json:"Mimetype"`
			Data     string `json:"Data"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v (%s)", err, rec.Body.String())
	}
	wantData := "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(raw)
	if !resp.Success || resp.Data.Mimetype != "image/jpeg" || resp.Data.Data != wantData {
		t.Fatalf("unexpected response: %+v", resp)
	}
}

func TestDownloadEndpointsSessionAndPayloadChecks(t *testing.T) {
	s := makeTestServer(t)
	if _, err := s.db.Exec("INSERT INTO users (id, name, token) VALUES ('dl-ep-user', 'DLEP', 'dl-ep-token')"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { userinfocache.Delete("dl-ep-token") })

	for _, path := range []string{
		"/chat/downloadimage",
		"/chat/downloadvideo",
		"/chat/downloadaudio",
		"/chat/downloaddocument",
		"/chat/downloadsticker",
	} {
		t.Run(path+" without session returns 500", func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
			req.Header.Set("token", "dl-ep-token")
			rec := httptest.NewRecorder()
			s.router.ServeHTTP(rec, req)
			if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "no session") {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
		})
	}

	t.Run("malformed JSON returns 400", func(t *testing.T) {
		handler := s.downloadMediaHandler("image", whatsmeow.MediaImage, func(context.Context, string, resolvedMediaDownload) ([]byte, error) {
			t.Fatal("downloader must not be called for invalid JSON")
			return nil, nil
		})
		req := httptest.NewRequest(http.MethodPost, "/chat/downloadimage", strings.NewReader(`{bad-json`))
		req = req.WithContext(context.WithValue(req.Context(), "userinfo", Values{m: map[string]string{"Id": "dl-ep-user"}}))
		rec := httptest.NewRecorder()
		handler(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
	})
}

// The pinned upstream client has no public setter for its CDN connection cache.
// Seed only that metadata so the real DownloadMediaWithPath URL construction
// and HTTP download run locally without a live WhatsApp session.
func seedDownloadTestMediaConn(t *testing.T, cli *whatsmeow.Client, host string) {
	t.Helper()
	field := reflect.ValueOf(cli).Elem().FieldByName("mediaConnCache")
	if !field.IsValid() || !field.CanAddr() || field.Type() != reflect.TypeOf((*whatsmeow.MediaConn)(nil)) {
		t.Fatal("whatsmeow media connection cache changed; update the download test fixture")
	}
	reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem().Set(reflect.ValueOf(&whatsmeow.MediaConn{
		FetchedAt: time.Now(), TTL: 3600, Hosts: []whatsmeow.MediaConnHost{{Hostname: host}},
	}))
}

func TestDownloadMediaURLQueryHandling(t *testing.T) {
	cases := []struct{ name, rawURL, directPath, wantPath, wantQuery string }{
		{"URL without query", "https://mmg.whatsapp.net/media/file.jpg", "", "/media/file.jpg", ""},
		{"URL with query", "https://mmg.whatsapp.net/media/file.jpg?ccb=9-4&oh=a%2Bb", "", "/media/file.jpg", "ccb=9-4&oh=a%2Bb"},
		{"URL with empty query", "https://mmg.whatsapp.net/media/file.jpg?", "", "/media/file.jpg", ""},
		{"escaped URL path", "https://mmg.whatsapp.net/media/a%3Fb.jpg", "", "/media/a%3Fb.jpg", ""},
		{"explicit path without query takes precedence", "https://mmg.whatsapp.net/ignored?x=y", "/media/file.jpg", "/media/file.jpg", ""},
		{"explicit path with query", "", "/media/file.jpg?ccb=9-4", "/media/file.jpg", "ccb=9-4"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := makeTestServer(t)
			raw := []byte("unencrypted channel media")
			sum := sha256.Sum256(raw)
			requests := make(chan string, 8)
			ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests <- r.URL.RequestURI()
				if r.URL.EscapedPath() != tc.wantPath || !r.URL.Query().Has("hash") || r.URL.Query().Get("mms-type") != "image" {
					http.NotFound(w, r)
					return
				}
				if tc.wantQuery != "" && !strings.HasPrefix(r.URL.RawQuery, tc.wantQuery+"&") {
					http.Error(w, "original query changed", http.StatusBadRequest)
					return
				}
				_, _ = w.Write(raw)
			}))
			defer ts.Close()
			endpoint, err := url.Parse(ts.URL)
			if err != nil {
				t.Fatal(err)
			}
			cli := whatsmeow.NewClient(&store.Device{}, nil)
			cli.SetMediaHTTPClient(ts.Client())
			seedDownloadTestMediaConn(t, cli, endpoint.Host)
			const userID = "download-query-user"
			clientManager.SetWhatsmeowClient(userID, cli)
			t.Cleanup(func() { clientManager.DeleteWhatsmeowClient(userID) })
			payload, err := json.Marshal(downloadMediaRequest{Url: tc.rawURL, DirectPath: tc.directPath, FileSHA256: sum[:], Mimetype: "image/jpeg"})
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/chat/downloadimage", bytes.NewReader(payload))
			req = req.WithContext(context.WithValue(req.Context(), "userinfo", Values{m: map[string]string{"Id": userID}}))
			rec := httptest.NewRecorder()
			s.DownloadImage()(rec, req)
			var requested string
			select {
			case requested = <-requests:
			default:
				t.Fatal("handler did not invoke the real HTTP downloader")
			}
			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s requested=%v", rec.Code, rec.Body.String(), requested)
			}
			var response struct{ Data struct{ Data string } }
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if response.Data.Data != "data:image/jpeg;base64,"+base64.StdEncoding.EncodeToString(raw) {
				t.Fatal("downloaded bytes changed")
			}
		})
	}
}
