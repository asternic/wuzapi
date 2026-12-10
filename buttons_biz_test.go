package main

import (
	"bytes"
	"encoding/hex"
	"testing"
	"time"

	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

func testCopyButtons() []*waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton {
	return []*waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton{{
		Name:             proto.String("cta_copy"),
		ButtonParamsJSON: proto.String(`{"copy_code":"000201PIX","display_text":"Copiar Pix"}`),
	}}
}

func TestNormalizeBizVariant(t *testing.T) {
	for _, ok := range []string{"", "v2", " V2 "} {
		if _, err := normalizeBizVariant(ok); err != nil {
			t.Errorf("normalizeBizVariant(%q) unexpected error: %v", ok, err)
		}
	}
	for _, bad := range []string{"v1", "v3", "full"} {
		if _, err := normalizeBizVariant(bad); err == nil {
			t.Errorf("normalizeBizVariant(%q) expected error", bad)
		}
	}
}

func TestBuildButtonsMessageDefaultUnchanged(t *testing.T) {
	ctx := &waE2E.ContextInfo{}
	msg, nodes, err := buildButtonsMessage(buttonsMessageInput{
		Body: "Pague", ContextInfo: ctx, Buttons: testCopyButtons(),
	}, bizVariantDefault, time.Unix(1700000000, 0), nil)
	if err != nil {
		t.Fatal(err)
	}
	im := msg.GetInteractiveMessage()
	if im.Header == nil || im.ContextInfo != ctx || msg.MessageContextInfo != nil {
		t.Fatalf("default shape changed: header=%v ctx=%v mci=%v", im.Header, im.ContextInfo, msg.MessageContextInfo)
	}
	if len(nodes) != 1 || nodes[0].Tag != "biz" || len(nodes[0].Attrs) != 0 {
		t.Fatalf("default biz changed: %v", nodes)
	}
	children := nodes[0].GetChildren()
	if len(children) != 1 || children[0].Tag != "interactive" {
		t.Fatalf("default biz children changed: %v", children)
	}
}

func TestBuildButtonsMessageV2(t *testing.T) {
	// 32 bytes de MessageSecret seguidos de 20 bytes de decision_id.
	seed := make([]byte, 52)
	for i := range seed {
		seed[i] = byte(i)
	}
	now := time.Unix(1765370000, 0)

	msg, nodes, err := buildButtonsMessage(buttonsMessageInput{
		Body: "Pague", ContextInfo: &waE2E.ContextInfo{}, Buttons: testCopyButtons(),
	}, bizVariantV2, now, bytes.NewReader(seed))
	if err != nil {
		t.Fatal(err)
	}

	if msg.ViewOnceMessage != nil || msg.ViewOnceMessageV2 != nil {
		t.Fatal("v2 must not wrap in viewOnce")
	}
	im := msg.GetInteractiveMessage()
	if im.Header != nil {
		t.Errorf("v2 without title/image must have nil Header, got %v", im.Header)
	}
	if im.ContextInfo != nil {
		t.Errorf("v2 must not send empty ContextInfo, got %v", im.ContextInfo)
	}
	if got := msg.GetMessageContextInfo().GetMessageSecret(); !bytes.Equal(got, seed[:32]) {
		t.Errorf("MessageSecret = %x, want %x", got, seed[:32])
	}
	if btns := im.GetNativeFlowMessage().GetButtons(); len(btns) != 1 || btns[0].GetName() != "cta_copy" {
		t.Errorf("unexpected buttons: %v", btns)
	}

	if len(nodes) != 1 {
		t.Fatalf("v2 must send exactly one extra node, got %d", len(nodes))
	}
	biz := nodes[0]
	if biz.Tag != "biz" {
		t.Fatalf("expected biz, got %s", biz.Tag)
	}
	wantAttrs := waBinary.Attrs{"actual_actors": "2", "host_storage": "2", "privacy_mode_ts": "1765370000"}
	for k, v := range wantAttrs {
		if biz.Attrs[k] != v {
			t.Errorf("biz attr %s = %v, want %v", k, biz.Attrs[k], v)
		}
	}
	children := biz.GetChildren()
	if len(children) != 2 || children[0].Tag != "interactive" || children[1].Tag != "quality_control" {
		t.Fatalf("biz children = %v, want [interactive quality_control]", children)
	}
	if a := children[0].Attrs; a["type"] != "native_flow" || a["v"] != "1" {
		t.Errorf("interactive attrs = %v", a)
	}
	nf := children[0].GetChildren()
	if len(nf) != 1 || nf[0].Tag != "native_flow" || nf[0].Attrs["v"] != "9" || nf[0].Attrs["name"] != "mixed" {
		t.Errorf("native_flow = %v", nf)
	}
	qc := children[1]
	if qc.Attrs["decision_id"] != hex.EncodeToString(seed[32:52]) || qc.Attrs["source_type"] != "third_party" {
		t.Errorf("quality_control attrs = %v", qc.Attrs)
	}
	ds := qc.GetChildren()
	if len(ds) != 1 || ds[0].Tag != "decision_source" || ds[0].Attrs["value"] != "df" {
		t.Errorf("decision_source = %v", ds)
	}
}

func TestBuildButtonsMessageV2TitleAndContext(t *testing.T) {
	stanza := "ABC"
	ctx := &waE2E.ContextInfo{StanzaID: &stanza}
	msg, _, err := buildButtonsMessage(buttonsMessageInput{
		Body: "Pague", Title: "Cobrança", ContextInfo: ctx, Buttons: testCopyButtons(),
	}, bizVariantV2, time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	im := msg.GetInteractiveMessage()
	if im.GetHeader().GetTitle() != "Cobrança" || im.GetHeader().HasMediaAttachment == nil || im.GetHeader().GetHasMediaAttachment() {
		t.Errorf("v2 title header = %v, want Title + HasMediaAttachment=false", im.Header)
	}
	if im.ContextInfo != ctx {
		t.Errorf("v2 must keep non-empty ContextInfo")
	}
	if len(msg.GetMessageContextInfo().GetMessageSecret()) != 32 {
		t.Errorf("MessageSecret must be 32 bytes")
	}
}
