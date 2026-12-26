package connector

import (
	"context"
	"encoding/base64"
	"sync"
	"sync/atomic"
	"time"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/status"

	"github.com/dib0/matrix-cantibeam/pkg/cantibeam"
)

const (
	unlinkTimeout = 20 * time.Second
	// How often the member's own account and the list of members are read again.
	accountInterval = time.Minute
	peopleInterval  = 5 * time.Minute
	// How often every chat is asked for deleted messages. The portal tells about a deleted message for
	// fifteen minutes, so this must stay well under that.
	deletionInterval = 5 * time.Minute
	// How often rooms are checked against the chats the member still has.
	goneInterval = time.Minute
	// How long a message waits for its chat's key before the room is told it could not be read.
	keyWait = time.Hour
	// The longest wait between two tries while the portal cannot be reached.
	maxBackoff = 2 * time.Minute
)

// Client is one member's link to the portal: it looks for news there and brings it to Matrix, and sends
// what the member writes in Matrix to the portal.
type Client struct {
	main  *Connector
	login *bridgev2.UserLogin
	meta  *UserLoginMetadata
	me    string

	api     *cantibeam.Client
	session *cantibeam.Session

	loggedIn atomic.Bool
	running  sync.Mutex
	stop     context.CancelFunc
	stopped  chan struct{}

	lock      sync.Mutex
	account   *cantibeam.Account
	accountAt time.Time
	people    map[string]cantibeam.Person
	peopleAt  time.Time
	chats     map[string]*chatState
	// metaLock guards what the bridge keeps with rooms and with the link (see PortalMetadata).
	metaLock sync.Mutex
}

// chatState is what the link remembers of a chat between two looks.
type chatState struct {
	// fetched is the number of the last message that was read from the portal and passed on.
	fetched int64
	// unread is the number of unread messages at the last look.
	unread int
	// creating is when the chat's room was last asked for.
	creating time.Time
	// deleted holds the deleted messages that were passed on already.
	deleted map[string]struct{}
	// waitUntil is when a message that waits for its key is looked at again.
	waitUntil time.Time
	// missing counts the looks in a row in which the member no longer had the chat.
	missing int
}

var (
	_ bridgev2.NetworkAPI           = (*Client)(nil)
	_ bridgev2.NetworkAPIWithUserID = (*Client)(nil)
	_ cantibeam.TokenStore          = (*Client)(nil)
)

// LoadUserLogin gives a stored link its client. Nothing is asked of the portal here.
func (c *Connector) LoadUserLogin(_ context.Context, login *bridgev2.UserLogin) error {
	meta, ok := login.Metadata.(*UserLoginMetadata)
	if !ok || meta == nil {
		meta = &UserLoginMetadata{}
		login.Metadata = meta
	}
	client := &Client{main: c, login: login, meta: meta, me: string(login.ID), chats: map[string]*chatState{}, people: map[string]cantibeam.Person{}}
	login.Client = client
	portal := meta.Portal
	if portal == "" {
		portal = c.Config.PortalURL
	}
	api, err := cantibeam.NewClient(portal, c.http, client)
	if err != nil {
		// The stored address is unusable: the link shows as signed out and can be made again.
		login.Log.Err(err).Msg("The stored portal address is unusable")
		return nil
	}
	privateKey, err := base64.StdEncoding.DecodeString(meta.PrivateKey)
	if err != nil || len(privateKey) == 0 || meta.RefreshToken == "" {
		return nil
	}
	client.api = api
	client.session = cantibeam.NewSession(api, client.me, privateKey)
	client.loggedIn.Store(true)
	return nil
}

// RefreshToken gives the link's refresh token.
func (c *Client) RefreshToken() string {
	c.metaLock.Lock()
	defer c.metaLock.Unlock()
	return c.meta.RefreshToken
}

// Save stores a new refresh token with the link. The portal has used up the old one by then, so this
// must reach the database.
func (c *Client) Save(ctx context.Context, refreshToken string) error {
	c.metaLock.Lock()
	c.meta.RefreshToken = refreshToken
	c.metaLock.Unlock()
	if refreshToken == "" {
		c.loggedIn.Store(false)
	}
	return c.login.Save(ctx)
}

// Connect starts looking for news. Problems show in the bridge state, not as an error.
func (c *Client) Connect(ctx context.Context) {
	if c.session == nil || !c.loggedIn.Load() {
		c.login.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateBadCredentials,
			Error:      "cantibeam-not-linked",
			Message:    "The bridge is not linked to the portal (any more). Sign in again.",
		})
		return
	}
	c.running.Lock()
	defer c.running.Unlock()
	if c.stop != nil {
		return
	}
	c.login.BridgeState.Send(status.BridgeState{StateEvent: status.StateConnecting})
	loopCtx, cancel := context.WithCancel(c.login.Log.WithContext(c.main.br.BackgroundCtx))
	c.stop, c.stopped = cancel, make(chan struct{})
	go c.loop(loopCtx, c.stopped)
}

// Disconnect stops looking for news.
func (c *Client) Disconnect() {
	c.running.Lock()
	stop, stopped := c.stop, c.stopped
	c.stop, c.stopped = nil, nil
	c.running.Unlock()
	if stop == nil {
		return
	}
	stop()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
	}
}

// IsLoggedIn says whether the link still stands, as far as known.
func (c *Client) IsLoggedIn() bool { return c.loggedIn.Load() }

// LogoutRemote removes the link on the portal.
func (c *Client) LogoutRemote(ctx context.Context) {
	c.Disconnect()
	if c.api != nil {
		ctx, cancel := context.WithTimeout(ctx, unlinkTimeout)
		defer cancel()
		c.api.Unlink(ctx)
	}
	c.loggedIn.Store(false)
}

// IsThisUser says whether a Cantibeam member is the one of this link.
func (c *Client) IsThisUser(_ context.Context, userID networkid.UserID) bool {
	return string(userID) == c.me
}

// GetUserID gives the Cantibeam member of this link.
func (c *Client) GetUserID() networkid.UserID { return networkid.UserID(c.me) }

// portalKey names the room of a chat. A chat of two members belongs to this link alone; a group's room
// is shared by every Matrix user of this bridge who is in the group.
func (c *Client) portalKey(conversation *cantibeam.Conversation) networkid.PortalKey {
	key := networkid.PortalKey{ID: networkid.PortalID(conversation.ID)}
	if conversation.Kind == cantibeam.KindDirect || c.main.br.Config.SplitPortals {
		key.Receiver = c.login.ID
	}
	return key
}

func (c *Client) sender(userID string) bridgev2.EventSender {
	sender := bridgev2.EventSender{Sender: networkid.UserID(userID)}
	if userID == c.me {
		sender.IsFromMe = true
		sender.SenderLogin = c.login.ID
	}
	return sender
}

func (c *Client) state(conversationID string) *chatState {
	c.lock.Lock()
	defer c.lock.Unlock()
	found := c.chats[conversationID]
	if found == nil {
		found = &chatState{deleted: map[string]struct{}{}}
		c.chats[conversationID] = found
	}
	return found
}

// maxFileBytes gives the largest file the portal takes, as last heard.
func (c *Client) maxFileBytes() int64 {
	c.lock.Lock()
	defer c.lock.Unlock()
	if c.account == nil || c.account.MaxFileBytes <= 0 {
		return 25 << 20
	}
	return c.account.MaxFileBytes
}

func (c *Client) isBlocked(userID string) bool {
	c.lock.Lock()
	defer c.lock.Unlock()
	if c.account == nil {
		return false
	}
	for _, blocked := range c.account.Blocked {
		if blocked == userID {
			return true
		}
	}
	return false
}
