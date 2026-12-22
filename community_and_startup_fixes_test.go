package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

func TestParseServerJIDRejectsMalformedExtraAtDeviceAndWhitespace(t *testing.T) {
	bad := []string{
		"123@g.us@evil",
		"123:5@g.us",
		"123:0@g.us",
		"123.0:0@g.us",
		"123:65536@g.us",
		"123.256@g.us",
		"123:0",
		"123.0",
		"123.1:2@g.us",
		"123 456@g.us",
		"123\n@g.us",
		"123\t@g.us",
		"123:1",
	}
	for _, input := range bad {
		if j, err := parseServerJID(input, types.GroupServer, "groupJID"); err == nil {
			t.Fatalf("parseServerJID(%q) accepted malformed JID as %s", input, j)
		}
	}
}

func TestDecodePictureRejectsOversizedPayload(t *testing.T) {
	// 8 MiB of 'A' characters exceeds the 5 MiB picture limit.
	huge := strings.Repeat("AAAA", 2*1024*1024)
	if _, err := decodePicture(huge); err == nil {
		t.Fatal("decodePicture accepted oversized payload")
	}
}

func TestNewsletterMarkViewedRejectsNonPositiveAndExcessiveIDs(t *testing.T) {
	const userID = "nl-markviewed-validate"
	clientManager.SetWhatsmeowClient(userID, whatsmeow.NewClient(&store.Device{}, nil))
	t.Cleanup(func() { clientManager.DeleteWhatsmeowClient(userID) })

	s := &server{}
	info := Values{m: map[string]string{"Id": userID}}

	tooMany := make([]int, 101)
	for i := range tooMany {
		tooMany[i] = i + 1
	}
	tooManyJSON, _ := json.Marshal(map[string]interface{}{
		"JID":       "120363000000@newsletter",
		"ServerIDs": tooMany,
	})

	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "zero-id", body: `{"JID":"120363000000@newsletter","ServerIDs":[0]}`},
		{name: "negative-id", body: `{"JID":"120363000000@newsletter","ServerIDs":[1,-2]}`},
		{name: "too-many-ids", body: string(tooManyJSON)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/newsletter/markviewed", strings.NewReader(tc.body))
			req = req.WithContext(context.WithValue(req.Context(), "userinfo", info))
			rec := httptest.NewRecorder()
			s.NewsletterMarkViewed()(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("%s status = %d, want 400 (%s)", tc.name, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestGetNewsletterInfoRejectsEmptyInviteKey(t *testing.T) {
	const userID = "nl-info-empty-key"
	clientManager.SetWhatsmeowClient(userID, whatsmeow.NewClient(&store.Device{}, nil))
	t.Cleanup(func() { clientManager.DeleteWhatsmeowClient(userID) })

	s := &server{}
	req := httptest.NewRequest(http.MethodGet, "/newsletter/info?code=https://whatsapp.com/channel/?ref=1", nil)
	req = req.WithContext(context.WithValue(req.Context(), "userinfo", Values{m: map[string]string{"Id": userID}}))
	rec := httptest.NewRecorder()
	s.GetNewsletterInfo()(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("GetNewsletterInfo(empty invite key) status = %d, want 400 (%s)", rec.Code, rec.Body.String())
	}
}

func TestGroupStatsSilentMembersIgnoresEmptySenderAndSupportsTZ(t *testing.T) {
	members := []groupMember{
		{JID: "111@lid", LID: "111@lid"},
		{JID: "222@lid", LID: "222@lid"},
		{JID: "333@lid", LID: "333@lid"},
	}
	day := time.Date(2026, 11, 20, 1, 30, 0, 0, time.UTC) // 2026-11-19 in America/Sao_Paulo, 2026-11-20 in UTC
	rows := []historyRow{
		{SenderJID: "", Timestamp: day, MessageType: "text"},
		{SenderJID: "111@lid", Timestamp: day, MessageType: "text"},
	}

	st := computeGroupStats(rows, members, time.UTC)
	if st.ActiveSenders != 1 || len(st.BySender) != 1 || st.BySender[0].Sender != "111@lid" {
		t.Errorf("unexpected sender counts: %d, %+v", st.ActiveSenders, st.BySender)
	}
	if st.Messages != 2 || st.ByType["text"] != 2 || len(st.ByDay) != 1 || st.ByDay[0].Messages != 2 {
		t.Error("messages without a sender must still count toward totals")
	}
	if st.SilentMembers != 2 {
		t.Fatalf("SilentMembers = %d, want 2 (empty sender row must not mark members active)", st.SilentMembers)
	}

	// Verify HTTP handler validates tz parameter and applies requested timezone.
	s := makeTestServer(t)
	const userID, token = "gstats-tz-user", "gstats-tz-token"
	seedClientHistory(t, s, userID, token, 100)
	clientManager.SetWhatsmeowClient(userID, whatsmeow.NewClient(&store.Device{}, nil))
	t.Cleanup(func() {
		clientManager.DeleteWhatsmeowClient(userID)
		deleteCachedUserInfo(token)
	})

	recent := time.Now().UTC().Truncate(24 * time.Hour).Add(30 * time.Minute) // 00:30 UTC (previous day in Sao Paulo)
	if err := s.saveMessageToHistory(userID, "120363000000@g.us", "111@lid", "m-tz-1", "text", "hi", "", "", "{}", recent); err != nil {
		t.Fatalf("seed message: %v", err)
	}

	handler := s.groupStatsHandler(func(context.Context, *whatsmeow.Client, types.JID) (*types.GroupInfo, error) {
		return &types.GroupInfo{GroupName: types.GroupName{Name: "TZ Group"}}, nil
	})
	info := Values{m: map[string]string{"Id": userID, "Token": token}}

	badReq := httptest.NewRequest(http.MethodGet, "/group/stats?groupJID=120363000000@g.us&tz=Invalid/Zone", nil)
	badReq = badReq.WithContext(context.WithValue(badReq.Context(), "userinfo", info))
	badRec := httptest.NewRecorder()
	handler(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("GroupStats(invalid tz) status = %d, want 400 (%s)", badRec.Code, badRec.Body.String())
	}

	utcReq := httptest.NewRequest(http.MethodGet, "/group/stats?groupJID=120363000000@g.us&tz=UTC", nil)
	utcReq = utcReq.WithContext(context.WithValue(utcReq.Context(), "userinfo", info))
	utcRec := httptest.NewRecorder()
	handler(utcRec, utcReq)
	if utcRec.Code != http.StatusOK {
		t.Fatalf("GroupStats(UTC) status = %d, want 200 (%s)", utcRec.Code, utcRec.Body.String())
	}
	var env struct {
		Data groupStats `json:"data"`
	}
	if err := json.Unmarshal(utcRec.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal GroupStats: %v", err)
	}
	wantDay := recent.UTC().Format("2006-01-02")
	if len(env.Data.ByDay) != 1 || env.Data.ByDay[0].Day != wantDay {
		t.Fatalf("GroupStats(tz=UTC) ByDay = %+v, want single day %s", env.Data.ByDay, wantDay)
	}
}

func TestStartupPendingClearedAfterManualConnectSessionExits(t *testing.T) {
	s := makeTestServer(t)
	insertStartupUser(t, s, "manual", "manual", 1)
	startupPending.setAll(map[string]time.Time{"manual": time.Now().Add(time.Hour)})
	t.Cleanup(startupPending.clear)

	kill, _, err := s.prepareClientStart("manual", true)
	if err != nil {
		t.Fatalf("prepareClientStart: %v", err)
	}
	// Once the manually started session exits, startupPending must NOT flip back to true.
	deleteKillChannel("manual", kill)

	if _, ok := startupConnectAt("manual"); ok {
		t.Fatal("user remained in startupPending after manual connect session exited")
	}
}

func TestNewsletterJIDRejectsDeviceAndAgentSegments(t *testing.T) {
	for _, input := range []string{"123:0@newsletter", "123.0:0@newsletter", "123:65536", "123.256"} {
		if _, err := parseServerJID(input, types.NewsletterServer, "JID"); err == nil {
			t.Errorf("accepted %q", input)
		}
	}
	if jid, err := parseServerJID("123-456@g.us", types.GroupServer, "JID"); err != nil || jid.User != "123-456" {
		t.Fatal("rejected legacy group identifier")
	}
}

func TestDecodePicturePaddedBoundary(t *testing.T) {
	for _, size := range []int{maxNewsletterPictureBytes - 1, maxNewsletterPictureBytes, maxNewsletterPictureBytes + 1} {
		value := base64.StdEncoding.EncodeToString(make([]byte, size))
		if size == maxNewsletterPictureBytes {
			value = "data:image/png;base64," + value
		}
		data, err := decodePicture(value)
		if size > maxNewsletterPictureBytes {
			if err == nil {
				t.Error("accepted one byte over the limit")
			}
		} else if err != nil || len(data) != size {
			t.Errorf("size %d decoded to %d bytes: %v", size, len(data), err)
		}
	}
}

func TestStdioGroupStatsForwardsTimezone(t *testing.T) {
	s := &server{router: mux.NewRouter()}
	s.router.HandleFunc("/group/stats", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("tz") != "America/Argentina/Buenos_Aires" || q.Get("days") != "7" || q.Get("groupJID") != "123@g.us" {
			t.Errorf("unexpected query %v", q)
		}
		_, _ = w.Write([]byte(`{"data":{}}`))
	})
	result := executeRequest(t, s, newRequest("stats", "group.stats", map[string]any{"groupJID": "123@g.us", "days": 7, "tz": "America/Argentina/Buenos_Aires", "token": "stats-test"}).toJSON(t))
	assertJSONRPC20Success(t, result, "stats")
}

func TestRejectedManualStartKeepsPendingEntry(t *testing.T) {
	s := makeTestServer(t)
	const id = "rejected-manual"
	insertStartupUser(t, s, id, id, 1)
	startupPending.setAll(map[string]time.Time{id: time.Now().Add(time.Hour)})
	t.Cleanup(startupPending.clear)
	stoppedStartupContext(t)
	kill, _, err := s.prepareClientStart(id, true)
	if kill != nil {
		deleteKillChannel(id, kill)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected shutdown cancellation, got %v", err)
	}
	if _, ok := startupConnectAt(id); !ok {
		t.Fatal("failed reservation consumed the pending entry")
	}
}
