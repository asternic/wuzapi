package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
)

func TestGroupStatsUnifiesSenderAliases(t *testing.T) {
	sent := time.Unix(1700000000, 0)
	members := []groupMember{{JID: "111@lid", LID: "111@lid", PhoneNumber: "5511999999999@s.whatsapp.net"}}
	rows := []historyRow{
		{SenderJID: "111:3@lid", Timestamp: sent, MessageType: "text"},
		{SenderJID: "5511999999999@s.whatsapp.net", Timestamp: sent, MessageType: "image"},
		{SenderJID: "5511999999999:5@s.whatsapp.net", Timestamp: sent, MessageType: "text"},
	}
	got := computeGroupStats(rows, members, time.UTC)
	if got.ActiveSenders != 1 || got.SilentMembers != 0 || len(got.BySender) != 1 || got.BySender[0].Messages != 3 {
		t.Fatalf("aliases counted as separate members: %+v", got)
	}
	if got.BySender[0].Sender != "111@lid" {
		t.Fatalf("expected the group's member JID, got %+v", got.BySender)
	}
}

func TestGroupStatsUsesSendTime(t *testing.T) {
	sent := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	stored := sent.AddDate(0, 0, 10)
	got := computeGroupStats([]historyRow{
		{SenderJID: "111@lid", Timestamp: stored, SentAt: &sent, MessageType: "text"},
	}, nil, time.UTC)
	if len(got.ByDay) != 1 || got.ByDay[0].Day != "2026-11-20" || got.BySender[0].LastAt != sent.Unix() {
		t.Fatalf("send time replaced by storage time: %+v", got)
	}
}

func TestGroupStatsHistoryAndOwner(t *testing.T) {
	historyDrivers(t, func(t *testing.T, db *sqlx.DB) {
		if err := initializeSchema(db); err != nil {
			t.Fatal(err)
		}
		const user = "group-stats-user"
		for _, id := range []string{user, "other-stats-user"} {
			if _, err := db.Exec(db.Rebind("INSERT INTO users (id,name,token,history) VALUES (?,?,?,100)"), id, id, id+"-test-token"); err != nil {
				t.Fatal(err)
			}
		}
		s := &server{db: db}
		ownerPN := types.NewJID("100", types.DefaultUserServer)
		ownerLID := types.NewJID("111", types.HiddenUserServer)
		group := types.NewJID("123", types.GroupServer)
		client := whatsmeow.NewClient(&store.Device{ID: &ownerPN, LID: ownerLID}, nil)
		clientManager.SetWhatsmeowClient(user, client)
		t.Cleanup(func() { clientManager.DeleteWhatsmeowClient(user) })
		sent := time.Now().AddDate(0, 0, -2).UTC().Truncate(time.Second)
		rows := []struct {
			id, sender, userID, chat string
			sentAt                   time.Time
		}{
			{"old-sync", "333@lid", user, group.String(), time.Now().AddDate(0, 0, -60)},
			{"old-boundary", "333@lid", user, group.String(), time.Now().AddDate(0, 0, -30).Add(-time.Minute)},
			{"api", "me", user, group.String(), sent},
			{"phone", ownerPN.String(), user, group.String(), sent},
			{"lid", "111:3@lid", user, group.String(), sent},
			{"legacy", "222@lid", user, group.String(), time.Time{}},
			{"old-legacy", "333@lid", user, group.String(), time.Time{}},
			{"other-user", "333@lid", "other-stats-user", group.String(), sent},
			{"other-group", "333@lid", user, "999@g.us", sent},
		}
		for _, row := range rows {
			if err := s.saveMessageToHistory(row.userID, row.chat, row.sender, row.id, "text", "hello", "", "", "{}", row.sentAt); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := db.Exec(db.Rebind("UPDATE message_history SET timestamp=? WHERE user_id=? AND message_id=?"), time.Now().AddDate(0, 0, -60), user, "old-legacy"); err != nil {
			t.Fatal(err)
		}
		handler := s.groupStatsHandler(func(ctx context.Context, gotClient *whatsmeow.Client, gotGroup types.JID) (*types.GroupInfo, error) {
			if gotClient != client || gotGroup != group {
				t.Fatal("unexpected account or group")
			}
			// The owner is exposed only as a LID: Store.GetLID must connect
			// both "me" and its PN to the group's canonical member.
			return &types.GroupInfo{JID: group, Participants: []types.GroupParticipant{
				{JID: ownerLID},
				{JID: types.NewJID("222", types.HiddenUserServer)},
				{JID: types.NewJID("333", types.HiddenUserServer)},
			}}, nil
		})
		req := httptest.NewRequest(http.MethodGet, "/group/stats?groupJID="+group.String()+"&days=30", nil)
		req = injectUserInfo(req, user)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		var response struct{ Data groupStats }
		if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		got := response.Data
		if got.Messages != 4 || got.ActiveSenders != 2 || got.MemberCount != 3 || got.SilentMembers != 1 {
			t.Fatalf("wrong dates, owner attribution, or user isolation: %+v", got)
		}
		if len(got.BySender) != 2 || got.BySender[0].Sender != ownerLID.String() || got.BySender[0].Messages != 3 || got.BySender[0].LastAt != sent.Unix() {
			t.Fatalf("own API and PN/LID sends were not combined: %+v", got.BySender)
		}
		loc, err := time.LoadLocation("America/Sao_Paulo")
		if err != nil {
			loc = time.UTC
		}
		if len(got.ByDay) != 2 || got.ByDay[0].Day != sent.In(loc).Format("2006-01-02") || got.ByDay[0].Messages != 3 {
			t.Fatalf("wrong message dates: %+v", got.ByDay)
		}
	})
}
