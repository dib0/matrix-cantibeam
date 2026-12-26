package connector

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"

	"github.com/dib0/matrix-cantibeam/pkg/cantibeam"
)

// The most characters of text in one message. The portal takes 32 KiB of encrypted body; this leaves
// room for any script and for a file's details.
const maxTextLength = 5000

var (
	_ bridgev2.RedactionHandlingNetworkAPI   = (*Client)(nil)
	_ bridgev2.ReadReceiptHandlingNetworkAPI = (*Client)(nil)
	_ bridgev2.RoomNameHandlingNetworkAPI    = (*Client)(nil)
)

// GetCapabilities says what a room can do: text and files with a caption, deleting, and read state.
// The chat has no replies, edits, reactions or formatting.
func (c *Client) GetCapabilities(_ context.Context, portal *bridgev2.Portal) *event.RoomFeatures {
	file := &event.FileFeatures{
		MimeTypes:        map[string]event.CapabilitySupportLevel{"*/*": event.CapLevelFullySupported},
		Caption:          event.CapLevelFullySupported,
		MaxCaptionLength: maxTextLength,
		MaxSize:          c.maxFileBytes() - 64,
	}
	features := &event.RoomFeatures{
		ID: fmt.Sprintf("nl.dib0.cantibeam.capabilities.2026_12_26+%d", file.MaxSize),
		File: event.FileFeatureMap{
			event.MsgImage: file,
			event.MsgVideo: file,
			event.MsgAudio: file,
			event.MsgFile:  file,
		},
		MaxTextLength: maxTextLength,
		Delete:        event.CapLevelFullySupported,
		ReadReceipts:  true,
	}
	if portal.RoomType != database.RoomTypeDM {
		features.State = event.StateFeatureMap{
			event.StateRoomName.Type: {Level: event.CapLevelFullySupported},
		}
	}
	return features
}

// HandleMatrixMessage sends what the member wrote in a room to its chat, encrypted with the chat's key.
func (c *Client) HandleMatrixMessage(ctx context.Context, msg *bridgev2.MatrixMessage) (*bridgev2.MatrixMessageResponse, error) {
	if c.session == nil {
		return nil, bridgev2.ErrNotLoggedIn
	}
	conversationID := string(msg.Portal.ID)
	// The message's id is chosen here, so that it arrives once when it has to be sent again, and so
	// that it is known as the bridge's own when the portal lists it among the new messages.
	messageID := cantibeam.NewID()
	msg.AddPendingToIgnore(networkid.TransactionID(messageID))

	var sent *cantibeam.Message
	var err error
	content := msg.Content
	switch content.MsgType {
	case event.MsgText, event.MsgNotice, event.MsgEmote:
		text := content.Body
		if content.MsgType == event.MsgEmote {
			text = "* " + text
		}
		if strings.TrimSpace(text) == "" {
			err = errors.New("an empty message cannot be sent")
		} else {
			sent, err = c.session.Send(ctx, conversationID, messageID, &cantibeam.Content{Text: text})
		}
	case event.MsgImage, event.MsgVideo, event.MsgAudio, event.MsgFile:
		sent, err = c.sendFile(ctx, conversationID, messageID, content)
	default:
		err = fmt.Errorf("the Cantibeam chat has no messages of the kind %s", content.MsgType)
	}
	if err != nil {
		msg.RemovePending(networkid.TransactionID(messageID))
		if errors.Is(err, cantibeam.ErrNoKey) {
			return nil, errors.New("you can write here once another member of this chat opens their chats: the key of this chat was not shared with you yet")
		}
		return nil, err
	}
	return &bridgev2.MatrixMessageResponse{
		DB: &database.Message{
			ID:        networkid.MessageID(sent.ID),
			SenderID:  networkid.UserID(c.me),
			Timestamp: sent.SentAt,
			Metadata:  &MessageMetadata{Seq: sent.Seq},
		},
		RemovePending: networkid.TransactionID(messageID),
	}, nil
}

func (c *Client) sendFile(ctx context.Context, conversationID, messageID string, content *event.MessageEventContent) (*cantibeam.Message, error) {
	limit := c.maxFileBytes() - 64
	if content.Info != nil && int64(content.Info.Size) > limit {
		return nil, fmt.Errorf("this file is too large to share: the portal takes at most %d MB", limit>>20)
	}
	data, err := c.main.br.Bot.DownloadMedia(ctx, content.URL, content.File)
	if err != nil {
		return nil, fmt.Errorf("the file could not be read from the Matrix server: %w", err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("this file is too large to share: the portal takes at most %d MB", limit>>20)
	}
	// With a file name of its own, the body is a caption.
	name, caption := content.FileName, ""
	if name == "" {
		name = content.Body
	} else if content.Body != name {
		caption = content.Body
	}
	mimeType := "application/octet-stream"
	if content.Info != nil && content.Info.MimeType != "" {
		mimeType = content.Info.MimeType
	}
	return c.session.SendFile(ctx, conversationID, messageID, fileName(name), mimeType, data, caption)
}

// HandleMatrixMessageRemove deletes a message on the portal that was deleted in its room. The portal
// lets a member delete their own messages, and a group's admins any message.
func (c *Client) HandleMatrixMessageRemove(ctx context.Context, msg *bridgev2.MatrixMessageRemove) error {
	if c.api == nil {
		return bridgev2.ErrNotLoggedIn
	}
	return c.api.DeleteMessage(ctx, string(msg.TargetMessage.ID))
}

// HandleMatrixReadReceipt tells the portal how far the member has read, so the count of unread messages
// on their other devices follows.
func (c *Client) HandleMatrixReadReceipt(ctx context.Context, msg *bridgev2.MatrixReadReceipt) error {
	if c.api == nil {
		return bridgev2.ErrNotLoggedIn
	}
	var seq int64
	if msg.ExactMessage != nil {
		if meta, ok := msg.ExactMessage.Metadata.(*MessageMetadata); ok && meta != nil {
			seq = meta.Seq
		}
	}
	if seq == 0 {
		// Not a message of the chat (a membership line, say): everything up to it was read.
		c.metaLock.Lock()
		seq = portalMeta(msg.Portal).LastSeq
		c.metaLock.Unlock()
	}
	if seq == 0 {
		return nil
	}
	return c.api.MarkRead(ctx, string(msg.Portal.ID), seq)
}

// HandleMatrixRoomName renames a group whose room was renamed. The portal lets a group's admins do this.
func (c *Client) HandleMatrixRoomName(ctx context.Context, msg *bridgev2.MatrixRoomName) (bool, error) {
	if c.api == nil {
		return false, bridgev2.ErrNotLoggedIn
	}
	if msg.Portal.RoomType == database.RoomTypeDM {
		return false, errors.New("a chat of two members has no name of its own")
	}
	name := strings.TrimSpace(msg.Content.Name)
	if name == "" {
		return false, errors.New("a group needs a name")
	}
	if _, err := c.api.RenameConversation(ctx, string(msg.Portal.ID), name); err != nil {
		return false, err
	}
	msg.Portal.Name = name
	msg.Portal.NameSet = true
	return true, nil
}
