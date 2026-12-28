package main

import (
	"testing"

	"go.mau.fi/whatsmeow"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

// Infer whatsmeow's private nodeExtraParams type so its real encoder can
// generate the automatic nodes offline, without any caller-supplied nodes.
func automaticMessageNodes[P any](encode func(waBinary.Node, *waE2E.Message, waBinary.Attrs, bool, P) []waBinary.Node, msg *waE2E.Message) []waBinary.Node {
	var params P
	return encode(waBinary.Node{Tag: "enc"}, msg, nil, false, params)
}

func TestListBusinessNode(t *testing.T) {
	list := &waE2E.ListMessage{ListType: waE2E.ListMessage_SINGLE_SELECT.Enum()}
	msg, extra := buildListEnvelope(list, "list-id")
	if extra.ID != "list-id" || extra.AdditionalNodes != nil || msg.GetDocumentWithCaptionMessage().GetMessage().GetListMessage() != list {
		t.Fatal("expected a wrapped list with the supplied ID and no manual nodes")
	}
	nodes := automaticMessageNodes(new(whatsmeow.Client).DangerousInternals().GetMessageContent, msg)
	if len(nodes) != 2 || nodes[1].Tag != "biz" {
		t.Fatalf("expected enc and one automatic biz node, got %v", nodes)
	}
	child := nodes[1].GetChildByTag("list")
	if child.Attrs["type"] != "single_select" || child.Attrs["v"] != "2" {
		t.Fatalf("unexpected list node: %v", child)
	}
}

func TestButtonBusinessNodes(t *testing.T) {
	im := &waE2E.InteractiveMessage{
		InteractiveMessage: &waE2E.InteractiveMessage_NativeFlowMessage_{
			NativeFlowMessage: &waE2E.InteractiveMessage_NativeFlowMessage{
				Buttons: []*waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton{{Name: proto.String("quick_reply")}},
			},
		},
	}
	for _, mode := range []string{"original", "fork", "viewonce"} {
		t.Run(mode, func(t *testing.T) {
			msg, manual, err := buildButtonEnvelope(im, mode, "")
			if err != nil {
				t.Fatal(err)
			}
			nodes := automaticMessageNodes(new(whatsmeow.Client).DangerousInternals().GetMessageContent, msg)
			if len(nodes) != 1 || len(manual) != 1 || manual[0].Tag != "biz" || manual[0].GetChildByTag("interactive").Attrs["type"] != "native_flow" {
				t.Fatal("expected exactly one manual native flow biz node and no automatic nodes beyond enc")
			}
		})
	}
}
