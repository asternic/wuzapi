package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/rs/zerolog/log"
	"github.com/vincent-petithory/dataurl"
	"go.mau.fi/whatsmeow"
)

type downloadMediaRequest struct {
	Url           string
	DirectPath    string
	MediaKey      []byte
	Mimetype      string
	FileEncSHA256 []byte
	FileSHA256    []byte
	FileLength    uint64
}

type resolvedMediaDownload struct {
	DirectPath    string
	MediaKey      []byte
	FileEncSHA256 []byte
	FileSHA256    []byte
	MediaType     whatsmeow.MediaType
	AllowNoHash   bool
}

type mediaDownloadFunc func(ctx context.Context, userID string, spec resolvedMediaDownload) ([]byte, error)

func nilIfEmptyBytes(b []byte) []byte {
	if len(b) == 0 {
		return nil
	}
	return b
}

func resolveMediaDirectPath(directPath, rawURL string) string {
	directPath = strings.TrimSpace(directPath)
	if directPath == "" {
		rawURL = strings.TrimSpace(rawURL)
		if rawURL == "" {
			return ""
		}
		parsed, err := url.Parse(rawURL)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			return ""
		}
		if parsed.Path == "" || parsed.Path == "/" {
			return ""
		}
		directPath = parsed.RequestURI()
	}
	// The pinned whatsmeow downloader appends &hash=... to this path.
	// Start a query when none exists so those parameters cannot alter the path.
	if !strings.Contains(directPath, "?") {
		directPath += "?"
	}
	return directPath
}

// prepareMediaDownload normalizes download parameters for both standard
// encrypted WhatsApp attachments and unencrypted Channel/Newsletter media
// (issue #241). JSON empty strings ("") decode into non-nil zero-length byte
// slices, which otherwise break whatsmeow's nil checks for unencrypted media.
func prepareMediaDownload(req downloadMediaRequest, mediaType whatsmeow.MediaType) (resolvedMediaDownload, error) {
	directPath := resolveMediaDirectPath(req.DirectPath, req.Url)
	if directPath == "" {
		return resolvedMediaDownload{}, whatsmeow.ErrNoURLPresent
	}

	mediaKey := nilIfEmptyBytes(req.MediaKey)
	fileEncSHA256 := nilIfEmptyBytes(req.FileEncSHA256)
	fileSHA256 := nilIfEmptyBytes(req.FileSHA256)

	// Unencrypted Channel/Newsletter media carries no FileEncSHA256 (or callers
	// copying required schema fields pass FileSHA256 with no MediaKey).
	unencrypted := fileEncSHA256 == nil || (mediaKey == nil && fileSHA256 != nil && bytes.Equal(fileEncSHA256, fileSHA256))
	if unencrypted {
		return resolvedMediaDownload{
			DirectPath:  directPath,
			FileSHA256:  fileSHA256,
			MediaType:   mediaType,
			AllowNoHash: fileSHA256 == nil,
		}, nil
	}

	if mediaKey == nil {
		return resolvedMediaDownload{}, errors.New("MediaKey is required for encrypted media")
	}

	return resolvedMediaDownload{
		DirectPath:    directPath,
		MediaKey:      mediaKey,
		FileEncSHA256: fileEncSHA256,
		FileSHA256:    fileSHA256,
		MediaType:     mediaType,
		AllowNoHash:   false,
	}, nil
}

func downloadWhatsmeowMedia(ctx context.Context, userID string, spec resolvedMediaDownload) ([]byte, error) {
	client := clientManager.GetWhatsmeowClient(userID)
	if client == nil {
		return nil, errors.New("no session")
	}
	return client.DownloadMediaWithPath(
		ctx,
		spec.DirectPath,
		spec.FileEncSHA256,
		spec.FileSHA256,
		spec.MediaKey,
		spec.MediaType,
		"",
		spec.AllowNoHash,
	)
}

func (s *server) downloadMediaHandler(kind string, mediaType whatsmeow.MediaType, download mediaDownloadFunc) http.HandlerFunc {
	checkSession := download == nil
	if download == nil {
		download = downloadWhatsmeowMedia
	}

	return func(w http.ResponseWriter, r *http.Request) {
		txtid := r.Context().Value("userinfo").(Values).Get("Id")

		if checkSession && clientManager.GetWhatsmeowClient(txtid) == nil {
			s.Respond(w, r, http.StatusInternalServerError, errors.New("no session"))
			return
		}

		var t downloadMediaRequest
		if err := json.NewDecoder(r.Body).Decode(&t); err != nil {
			s.Respond(w, r, http.StatusBadRequest, errors.New("could not decode Payload"))
			return
		}

		spec, err := prepareMediaDownload(t, mediaType)
		if err != nil {
			log.Error().Err(err).Msg("failed to download " + kind)
			s.Respond(w, r, http.StatusInternalServerError, fmt.Errorf("failed to download %s %v", kind, err))
			return
		}

		data, err := download(r.Context(), txtid, spec)
		if err != nil {
			log.Error().Err(err).Msg("failed to download " + kind)
			s.Respond(w, r, http.StatusInternalServerError, fmt.Errorf("failed to download %s %v", kind, err))
			return
		}

		dataURL := dataurl.New(data, t.Mimetype)
		response := map[string]interface{}{"Mimetype": t.Mimetype, "Data": dataURL.String()}
		responseJson, err := json.Marshal(response)
		if err != nil {
			s.Respond(w, r, http.StatusInternalServerError, err)
			return
		}
		s.Respond(w, r, http.StatusOK, string(responseJson))
	}
}
