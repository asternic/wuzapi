package main

import "go.mau.fi/whatsmeow/types/events"

// appStateFromFullSync excludes snapshot replays from the new change events.
// Use the pinned event types explicitly so upstream field changes fail at build
// time. PushName and BusinessName have no FromFullSync field in whatsmeow.
func appStateFromFullSync(rawEvt any) bool {
	switch evt := rawEvt.(type) {
	case *events.Archive:
		return evt != nil && evt.FromFullSync
	case *events.Pin:
		return evt != nil && evt.FromFullSync
	case *events.Mute:
		return evt != nil && evt.FromFullSync
	case *events.Star:
		return evt != nil && evt.FromFullSync
	case *events.DeleteChat:
		return evt != nil && evt.FromFullSync
	case *events.ClearChat:
		return evt != nil && evt.FromFullSync
	case *events.MarkChatAsRead:
		return evt != nil && evt.FromFullSync
	case *events.DeleteForMe:
		return evt != nil && evt.FromFullSync
	case *events.Contact:
		return evt != nil && evt.FromFullSync
	case *events.LabelEdit:
		return evt != nil && evt.FromFullSync
	case *events.LabelAssociationChat:
		return evt != nil && evt.FromFullSync
	case *events.LabelAssociationMessage:
		return evt != nil && evt.FromFullSync
	default:
		return false
	}
}
