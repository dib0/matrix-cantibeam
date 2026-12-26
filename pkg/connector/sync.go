package connector

import (
	"context"
	"errors"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/bridgev2/status"

	"github.com/dib0/matrix-cantibeam/pkg/cantibeam"
)

const (
	// The most pages of messages one look reads of one chat; the rest comes with the next looks.
	maxPagesPerLook = 10
	// How long a chat is left alone after a message was found to wait for its key.
	keyRetry = 30 * time.Second
)

// errStopped ends the loop for good: the link is gone or its keys changed.
var errStopped = errors.New("the link stopped")

// loop looks for news until it is told to stop. The portal has no way to push, so this asks, like the
// portal's own apps do.
func (c *Client) loop(ctx context.Context, stopped chan struct{}) {
	defer close(stopped)
	log := zerolog.Ctx(ctx)
	var lastGone, lastDeletions time.Time
	connected := false
	failures := 0
	for {
		wait := c.main.Config.pollInterval()
		err := c.look(ctx, &lastGone, &lastDeletions)
		switch {
		case ctx.Err() != nil:
			return
		case errors.Is(err, errStopped):
			return
		case cantibeam.Is(err, cantibeam.Unlinked):
			log.Warn().Err(err).Msg("The portal no longer accepts this link")
			c.loggedIn.Store(false)
			c.login.BridgeState.Send(status.BridgeState{
				StateEvent: status.StateBadCredentials,
				Error:      "cantibeam-unlinked",
				Message:    "The link with the portal was removed. Sign in again.",
			})
			return
		case err != nil:
			failures++
			connected = false
			log.Warn().Err(err).Int("failures", failures).Msg("Looking for news failed")
			c.login.BridgeState.Send(status.BridgeState{
				StateEvent: status.StateTransientDisconnect,
				Error:      "cantibeam-unreachable",
				Message:    err.Error(),
			})
			wait = min(wait<<min(failures, 6), maxBackoff)
		default:
			failures = 0
			if !connected {
				connected = true
				c.login.BridgeState.Send(status.BridgeState{StateEvent: status.StateConnected})
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// look asks the portal once what is new and passes it on.
func (c *Client) look(ctx context.Context, lastGone, lastDeletions *time.Time) error {
	if err := c.refreshAccount(ctx); err != nil {
		return err
	}
	list, err := c.api.Conversations(ctx)
	if err != nil {
		return err
	}
	sweep := time.Since(*lastDeletions) >= deletionInterval
	var firstErr error
	for i := range list {
		if err = c.syncChat(ctx, &list[i], sweep); err != nil {
			if ctx.Err() != nil || cantibeam.Is(err, cantibeam.Unlinked) {
				return err
			}
			// One chat that fails must not hold up the others.
			zerolog.Ctx(ctx).Warn().Err(err).Str("conversation_id", list[i].ID).Msg("A chat could not be brought up to date")
			if firstErr == nil && cantibeam.Is(err, cantibeam.Unreachable) {
				firstErr = err
			}
		}
	}
	if sweep && firstErr == nil {
		*lastDeletions = time.Now()
	}
	if time.Since(*lastGone) >= goneInterval {
		*lastGone = time.Now()
		c.removeGone(ctx, list)
	}
	return firstErr
}

// refreshAccount reads the member's account once a minute: the limits, who is blocked, and whether the
// chat keys are still the ones the bridge holds.
func (c *Client) refreshAccount(ctx context.Context) error {
	c.lock.Lock()
	fresh := c.account != nil && time.Since(c.accountAt) < accountInterval
	c.lock.Unlock()
	if fresh {
		return nil
	}
	account, err := c.api.Account(ctx)
	if err != nil {
		return err
	}
	if account.Identity == nil || account.Identity.PublicKey != c.meta.PublicKey {
		zerolog.Ctx(ctx).Warn().Msg("The member's chat keys changed on the portal")
		c.login.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateBadCredentials,
			Error:      "cantibeam-keys-changed",
			Message:    "You chose a new chat password, so your chat keys changed. Sign in to the bridge again.",
		})
		return errStopped
	}
	c.lock.Lock()
	c.account, c.accountAt = account, time.Now()
	c.lock.Unlock()
	if account.Name != "" && account.Name != c.login.RemoteName {
		c.login.RemoteName = account.Name
		if err = c.login.Save(ctx); err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("The member's new name could not be stored")
		}
	}
	return nil
}

// syncChat brings one chat up to date: its room, its new messages, what was deleted and what was read.
func (c *Client) syncChat(ctx context.Context, conversation *cantibeam.Conversation, sweep bool) error {
	state := c.state(conversation.ID)
	state.missing = 0
	if conversation.WaitingForKeys {
		if err := c.session.ShareKeys(ctx, conversation.ID); err != nil {
			zerolog.Ctx(ctx).Debug().Err(err).Str("conversation_id", conversation.ID).Msg("The chat's key could not be passed on")
		}
	}
	key := c.portalKey(conversation)
	portal, err := c.main.br.GetExistingPortalByKey(ctx, key)
	if err != nil {
		return err
	}
	if portal == nil || portal.MXID == "" {
		return c.createRoom(ctx, conversation, key, state)
	}
	cursor := c.cursor(ctx, portal, conversation, state)
	switch {
	case conversation.LastSeq > cursor && time.Now().Before(state.waitUntil):
		// A message waits for its key; it was looked at a moment ago.
	case conversation.LastSeq > cursor:
		if err = c.fetch(ctx, conversation, portal, state, cursor); err != nil {
			return err
		}
	case sweep:
		// Nothing new: ask only for what was deleted.
		page, err := c.api.MessagesAfter(ctx, conversation.ID, conversation.LastSeq)
		if err != nil {
			return err
		}
		c.passDeletions(key, state, page.Deleted)
	}
	// Read on another device: the room is read too.
	if conversation.Unread == 0 && state.unread > 0 {
		c.login.QueueRemoteEvent(&simplevent.Receipt{
			EventMeta: simplevent.EventMeta{Type: bridgev2.RemoteEventReadReceipt, PortalKey: key, Sender: c.sender(c.me)},
			ReadUpTo:  conversation.LastMessageAt,
		})
	}
	state.unread = conversation.Unread
	return nil
}

// createRoom asks for the room of a chat that has none yet.
func (c *Client) createRoom(ctx context.Context, conversation *cantibeam.Conversation, key networkid.PortalKey, state *chatState) error {
	if time.Since(state.creating) < 2*time.Minute {
		return nil // Asked for a moment ago.
	}
	detail, err := c.session.Refresh(ctx, conversation.ID)
	if err != nil {
		return err
	}
	state.creating = time.Now()
	info := c.chatInfo(detail)
	first := c.firstSeq(conversation)
	info.ExtraUpdates = func(_ context.Context, portal *bridgev2.Portal) bool {
		return c.start(portal, first)
	}
	c.login.QueueRemoteEvent(&simplevent.ChatResync{
		EventMeta: simplevent.EventMeta{
			Type:         bridgev2.RemoteEventChatResync,
			PortalKey:    key,
			CreatePortal: true,
			Timestamp:    conversation.LastMessageAt,
		},
		ChatInfo: info,
	})
	return nil
}

// firstSeq chooses where a new room starts: the latest messages, and every unread one.
func (c *Client) firstSeq(conversation *cantibeam.Conversation) int64 {
	return max(0, conversation.LastSeq-int64(max(c.main.Config.InitialMessages, conversation.Unread, 0)))
}

// start notes where a new room starts; false when that was noted before.
func (c *Client) start(portal *bridgev2.Portal, seq int64) bool {
	c.metaLock.Lock()
	defer c.metaLock.Unlock()
	meta := portalMeta(portal)
	if meta.Started {
		return false
	}
	meta.Started, meta.LastSeq = true, seq
	return true
}

func portalMeta(portal *bridgev2.Portal) *PortalMetadata {
	meta, ok := portal.Metadata.(*PortalMetadata)
	if !ok || meta == nil {
		meta = &PortalMetadata{}
		portal.Metadata = meta
	}
	return meta
}

// cursor gives the number of the last message of a chat that was passed on.
func (c *Client) cursor(ctx context.Context, portal *bridgev2.Portal, conversation *cantibeam.Conversation, state *chatState) int64 {
	// A room that was not made by a look (a chat started from Matrix) starts here.
	if c.start(portal, c.firstSeq(conversation)) {
		if err := portal.Save(ctx); err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("The room's start could not be stored")
		}
	}
	c.metaLock.Lock()
	defer c.metaLock.Unlock()
	state.fetched = max(state.fetched, portalMeta(portal).LastSeq)
	return state.fetched
}

// advance stores that the messages up to seq went to Matrix.
func (c *Client) advance(ctx context.Context, portal *bridgev2.Portal, seq int64) {
	c.metaLock.Lock()
	meta := portalMeta(portal)
	changed := seq > meta.LastSeq
	if changed {
		meta.LastSeq, meta.Started = seq, true
	}
	c.metaLock.Unlock()
	if changed {
		if err := portal.Save(ctx); err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("The room's last message could not be stored")
		}
	}
}

// incoming is a message on its way to Matrix.
type incoming struct {
	message *cantibeam.Message
	// content is what the message says; nil when it could not be read, and then notice says why.
	content *cantibeam.Content
	notice  string
}

// fetch reads the messages of a chat after cursor and passes them on, in order.
func (c *Client) fetch(ctx context.Context, conversation *cantibeam.Conversation, portal *bridgev2.Portal, state *chatState, cursor int64) error {
	key := portal.PortalKey
	for pages := 0; pages < maxPagesPerLook && cursor < conversation.LastSeq; pages++ {
		page, err := c.api.MessagesAfter(ctx, conversation.ID, cursor)
		if err != nil {
			return err
		}
		var events []*simplevent.Message[*incoming]
		resync := false
		reached := cursor
		for i := range page.Messages {
			message := &page.Messages[i]
			item, wait, err := c.read(ctx, conversation, message)
			if err != nil {
				return err
			}
			if wait {
				// Its key is on the way: this message and what follows come with a later look.
				state.waitUntil = time.Now().Add(keyRetry)
				break
			}
			reached = message.Seq
			if message.Kind == cantibeam.KindSystem {
				resync = true
			}
			if item != nil {
				events = append(events, c.messageEvent(key, item))
			}
		}
		// The room's last message is stored as its events are taken up, so that a message is not
		// lost when the bridge stops in between. The last event also covers what was left out after it.
		for i, evt := range events {
			upTo := evt.Data.message.Seq
			if i == len(events)-1 {
				upTo = reached
			}
			evt.PreHandleFunc = func(ctx context.Context, portal *bridgev2.Portal) { c.advance(ctx, portal, upTo) }
			c.login.QueueRemoteEvent(evt)
		}
		if resync {
			// Members or the name changed.
			c.queueResync(ctx, conversation.ID, key, reached)
		} else if len(events) == 0 && reached > cursor {
			c.advance(ctx, portal, reached)
		}
		c.passDeletions(key, state, page.Deleted)
		if reached == cursor {
			break
		}
		cursor, state.fetched = reached, reached
	}
	return nil
}

// read opens a message. It gives nil for a message that does not go to Matrix, and wait when the
// message's key may still come.
func (c *Client) read(ctx context.Context, conversation *cantibeam.Conversation, message *cantibeam.Message) (item *incoming, wait bool, err error) {
	if message.Kind != cantibeam.KindText || message.Deleted || message.SenderID == "" {
		return nil, false, nil
	}
	if conversation.Kind == cantibeam.KindGroup && c.isBlocked(message.SenderID) {
		return nil, false, nil // The member blocks this sender: their messages are left out.
	}
	content, err := c.session.Open(ctx, conversation.ID, message)
	switch {
	case err == nil:
		return &incoming{message: message, content: content}, false, nil
	case errors.Is(err, cantibeam.ErrNoKey):
		detail, detailErr := c.session.Detail(ctx, conversation.ID)
		if detailErr != nil {
			return nil, false, detailErr
		}
		if message.KeyVersion < detail.KeyVersion {
			return nil, false, nil // Written before this member was in the chat: its key never comes.
		}
		if time.Since(message.SentAt) < keyWait {
			return nil, true, nil
		}
		return &incoming{message: message, notice: "This message could not be read: the key of this chat was not shared with you. It comes when another member of the chat opens their chats."}, false, nil
	case errors.Is(err, cantibeam.ErrWrongKey):
		return &incoming{message: message, notice: "This message could not be read."}, false, nil
	default:
		return nil, false, err
	}
}

func (c *Client) messageEvent(key networkid.PortalKey, item *incoming) *simplevent.Message[*incoming] {
	return &simplevent.Message[*incoming]{
		EventMeta: simplevent.EventMeta{
			Type:      bridgev2.RemoteEventMessage,
			PortalKey: key,
			Sender:    c.sender(item.message.SenderID),
			Timestamp: item.message.SentAt,
			LogContext: func(ctx zerolog.Context) zerolog.Context {
				return ctx.Str("message_id", item.message.ID).Int64("seq", item.message.Seq)
			},
		},
		Data:               item,
		ID:                 networkid.MessageID(item.message.ID),
		TransactionID:      networkid.TransactionID(item.message.ID),
		ConvertMessageFunc: c.convertMessage,
	}
}

// queueResync has the room's members and name read again, and stores the room's last message with it.
func (c *Client) queueResync(ctx context.Context, conversationID string, key networkid.PortalKey, upTo int64) {
	detail, err := c.session.Refresh(ctx, conversationID)
	if err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Str("conversation_id", conversationID).Msg("The chat's members could not be read")
		return
	}
	c.login.QueueRemoteEvent(&simplevent.ChatResync{
		EventMeta: simplevent.EventMeta{
			Type:          bridgev2.RemoteEventChatResync,
			PortalKey:     key,
			PreHandleFunc: func(ctx context.Context, portal *bridgev2.Portal) { c.advance(ctx, portal, upTo) },
		},
		ChatInfo: c.chatInfo(detail),
	})
}

// passDeletions has the messages that were deleted on the portal deleted in the room, each once.
func (c *Client) passDeletions(key networkid.PortalKey, state *chatState, deleted []string) {
	if len(state.deleted) > 2000 {
		clear(state.deleted) // The portal stops telling after fifteen minutes; the rest is ignored as unknown.
	}
	for _, id := range deleted {
		if _, done := state.deleted[id]; done {
			continue
		}
		state.deleted[id] = struct{}{}
		c.login.QueueRemoteEvent(&simplevent.MessageRemove{
			EventMeta:     simplevent.EventMeta{Type: bridgev2.RemoteEventMessageRemove, PortalKey: key},
			TargetMessage: networkid.MessageID(id),
		})
	}
}

// removeGone takes the member out of the rooms of chats they no longer have: they left or were removed,
// or the chat was deleted or disappeared with its service.
func (c *Client) removeGone(ctx context.Context, list []cantibeam.Conversation) {
	have := make(map[networkid.PortalID]struct{}, len(list))
	for i := range list {
		have[networkid.PortalID(list[i].ID)] = struct{}{}
	}
	rooms, err := c.main.br.DB.UserPortal.GetAllForLogin(ctx, c.login.UserLogin)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("The member's rooms could not be listed")
		return
	}
	for _, room := range rooms {
		if _, ok := have[room.Portal.ID]; ok {
			continue
		}
		state := c.state(string(room.Portal.ID))
		// Twice in a row, so that one odd answer does not cost a room.
		if state.missing++; state.missing < 2 {
			continue
		}
		zerolog.Ctx(ctx).Info().Str("conversation_id", string(room.Portal.ID)).Msg("The member no longer has this chat: leaving its room")
		c.login.QueueRemoteEvent(&simplevent.ChatDelete{
			EventMeta: simplevent.EventMeta{Type: bridgev2.RemoteEventChatDelete, PortalKey: room.Portal},
			OnlyForMe: true,
		})
		c.session.Forget(string(room.Portal.ID))
		c.lock.Lock()
		delete(c.chats, string(room.Portal.ID))
		c.lock.Unlock()
	}
}
