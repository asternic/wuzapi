package main

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

// BizVariant values accepted by /chat/send/buttons.
//
//   - "" (default): legacy shape, unchanged.
//   - "v2": shape measured as delivered/rendered in whatsmeow PR #1235 and
//     evolution-go PR #246 (full <biz> node with quality_control, nil/clean
//     Header, MessageContextInfo.MessageSecret, no empty ContextInfo).
const (
	bizVariantDefault = ""
	bizVariantV2      = "v2"
)

// normalizeBizVariant validates the optional BizVariant request field.
func normalizeBizVariant(v string) (string, error) {
	v = strings.ToLower(strings.TrimSpace(v))
	switch v {
	case bizVariantDefault, bizVariantV2:
		return v, nil
	default:
		return "", fmt.Errorf("invalid BizVariant %q: accepted values are \"v2\" or empty", v)
	}
}

// buttonsMessageInput holds what SendButtons has already parsed/uploaded.
type buttonsMessageInput struct {
	Body        string
	Title       string
	Footer      string
	Image       *waE2E.ImageMessage // nil when there is no image header
	ContextInfo *waE2E.ContextInfo  // never nil; may be empty
	Buttons     []*waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton
}

// buildButtonsMessage assembles the InteractiveMessage and the extra stanza
// nodes for SendButtons. It does no network I/O so it can be unit-tested.
// randReader is only used by the v2 variant (crypto/rand.Reader when nil).
func buildButtonsMessage(in buttonsMessageInput, variant string, now time.Time, randReader io.Reader) (*waE2E.Message, []waBinary.Node, error) {
	if variant == bizVariantV2 {
		return buildButtonsMessageV2(in, now, randReader)
	}
	return buildButtonsMessageDefault(in), defaultButtonsBizNodes(), nil
}

// buildButtonsMessageDefault is the legacy shape (behaviour kept as-is).
func buildButtonsMessageDefault(in buttonsMessageInput) *waE2E.Message {
	interactiveMsg := &waE2E.InteractiveMessage{
		Header:      &waE2E.InteractiveMessage_Header{},
		Body:        &waE2E.InteractiveMessage_Body{Text: proto.String(in.Body)},
		ContextInfo: in.ContextInfo,
		InteractiveMessage: &waE2E.InteractiveMessage_NativeFlowMessage_{
			NativeFlowMessage: &waE2E.InteractiveMessage_NativeFlowMessage{
				Buttons:        in.Buttons,
				MessageVersion: proto.Int32(1),
			},
		},
	}

	if in.Footer != "" {
		interactiveMsg.Footer = &waE2E.InteractiveMessage_Footer{Text: proto.String(in.Footer)}
	}

	// Prioridade para Imagem no Header, senão usa Título (Texto)
	if in.Image != nil {
		interactiveMsg.Header.HasMediaAttachment = proto.Bool(true)
		interactiveMsg.Header.Media = &waE2E.InteractiveMessage_Header_ImageMessage{ImageMessage: in.Image}
	} else if in.Title != "" {
		interactiveMsg.Header.Title = proto.String(in.Title)
	}

	return &waE2E.Message{InteractiveMessage: interactiveMsg}
}

// defaultButtonsBizNodes is the legacy <biz> node (Fundamental para renderizar os botões).
func defaultButtonsBizNodes() []waBinary.Node {
	return []waBinary.Node{{
		Tag: "biz",
		Content: []waBinary.Node{{
			Tag:   "interactive",
			Attrs: waBinary.Attrs{"type": "native_flow", "v": "1"},
			Content: []waBinary.Node{{
				Tag:   "native_flow",
				Attrs: waBinary.Attrs{"v": "9", "name": "mixed"},
			}},
		}},
	}}
}

// buildButtonsMessageV2 builds the "v2" shape. No viewOnce wrapper, no <bot>
// node and exactly one <biz> node.
func buildButtonsMessageV2(in buttonsMessageInput, now time.Time, randReader io.Reader) (*waE2E.Message, []waBinary.Node, error) {
	if randReader == nil {
		randReader = rand.Reader
	}

	messageSecret := make([]byte, 32)
	if _, err := io.ReadFull(randReader, messageSecret); err != nil {
		return nil, nil, fmt.Errorf("could not generate message secret: %w", err)
	}
	decisionID := make([]byte, 20)
	if _, err := io.ReadFull(randReader, decisionID); err != nil {
		return nil, nil, fmt.Errorf("could not generate decision id: %w", err)
	}

	interactiveMsg := &waE2E.InteractiveMessage{
		Body: &waE2E.InteractiveMessage_Body{Text: proto.String(in.Body)},
		InteractiveMessage: &waE2E.InteractiveMessage_NativeFlowMessage_{
			NativeFlowMessage: &waE2E.InteractiveMessage_NativeFlowMessage{
				Buttons:        in.Buttons,
				MessageVersion: proto.Int32(1),
			},
		},
	}

	// Header: nil sem título/imagem; com imagem mantém a mídia; com título,
	// HasMediaAttachment=false explícito.
	if in.Image != nil {
		interactiveMsg.Header = &waE2E.InteractiveMessage_Header{
			HasMediaAttachment: proto.Bool(true),
			Media:              &waE2E.InteractiveMessage_Header_ImageMessage{ImageMessage: in.Image},
		}
	} else if in.Title != "" {
		interactiveMsg.Header = &waE2E.InteractiveMessage_Header{
			Title:              proto.String(in.Title),
			HasMediaAttachment: proto.Bool(false),
		}
	}

	if in.Footer != "" {
		interactiveMsg.Footer = &waE2E.InteractiveMessage_Footer{Text: proto.String(in.Footer)}
	}

	// ContextInfo só quando há citação/menção (nunca vazio).
	if in.ContextInfo != nil && !proto.Equal(in.ContextInfo, &waE2E.ContextInfo{}) {
		interactiveMsg.ContextInfo = in.ContextInfo
	}

	msg := &waE2E.Message{
		InteractiveMessage: interactiveMsg,
		MessageContextInfo: &waE2E.MessageContextInfo{MessageSecret: messageSecret},
	}

	// <biz> completo, como em whatsmeow PR #1235: quality_control é irmão de
	// interactive, ambos filhos diretos de biz.
	nodes := []waBinary.Node{{
		Tag: "biz",
		Attrs: waBinary.Attrs{
			"actual_actors":   "2",
			"host_storage":    "2",
			"privacy_mode_ts": strconv.FormatInt(now.Unix(), 10),
		},
		Content: []waBinary.Node{
			{
				Tag:   "interactive",
				Attrs: waBinary.Attrs{"type": "native_flow", "v": "1"},
				Content: []waBinary.Node{{
					Tag:   "native_flow",
					Attrs: waBinary.Attrs{"v": "9", "name": "mixed"},
				}},
			},
			{
				Tag:   "quality_control",
				Attrs: waBinary.Attrs{"decision_id": hex.EncodeToString(decisionID), "source_type": "third_party"},
				Content: []waBinary.Node{{
					Tag:   "decision_source",
					Attrs: waBinary.Attrs{"value": "df"},
				}},
			},
		},
	}}

	return msg, nodes, nil
}
