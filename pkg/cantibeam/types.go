package cantibeam

import "time"

// The messages of the portal's chat API (ChatContracts.cs in Cantibeam). Ids are GUIDs in their usual
// lower-case form.

const (
	// KindGroup and KindDirect are the two kinds of chat.
	KindGroup  = "group"
	KindDirect = "direct"

	// KindText is a message a member wrote; KindSystem is a line the portal added itself.
	KindText   = "text"
	KindSystem = "system"

	// PageSize is the most messages one request returns.
	PageSize = 50
)

// The events of the lines the portal adds to a chat itself.
const (
	EventCreated = "created"
	EventAdded   = "added"
	EventRemoved = "removed"
	EventLeft    = "left"
	EventRenamed = "renamed"
	EventNewKeys = "newkeys"
)

// Identity holds a member's chat keys as the portal keeps them: the private key only in its
// password-wrapped form.
type Identity struct {
	PublicKey         string `json:"publicKey"`
	WrappedPrivateKey string `json:"wrappedPrivateKey"`
	Salt              string `json:"salt"`
	Iterations        int    `json:"iterations"`
	Version           int    `json:"version"`
}

// Account says who uses the chat, their keys (nil until a chat password was set) and the portal's limits.
type Account struct {
	UserID       string    `json:"userId"`
	Name         string    `json:"name"`
	PhotoVersion int       `json:"photoVersion"`
	Identity     *Identity `json:"identity"`
	MaxFileBytes int64     `json:"maxFileBytes"`
	FileDays     int       `json:"fileDays"`
	// Blocked lists the members this member blocks: their messages are left out.
	Blocked []string `json:"blocked"`
}

// Person is a member of the organisation, to start a chat with.
type Person struct {
	ID           string  `json:"id"`
	Name         string  `json:"name"`
	PhotoVersion int     `json:"photoVersion"`
	PublicKey    *string `json:"publicKey"`
}

// Choices lists everyone a chat can be started with.
type Choices struct {
	People []Person `json:"people"`
}

// Conversation is a chat in the list.
type Conversation struct {
	ID            string    `json:"id"`
	Kind          string    `json:"kind"`
	Name          string    `json:"name"`
	OtherUserID   *string   `json:"otherUserId"`
	PhotoVersion  int       `json:"photoVersion"`
	LastSeq       int64     `json:"lastSeq"`
	LastMessageAt time.Time `json:"lastMessageAt"`
	Unread        int       `json:"unread"`
	ScheduleID    *string   `json:"scheduleId"`
	// ExpiresOn is the day (yyyy-MM-dd) a temporary group disappears with its service.
	ExpiresOn *string `json:"expiresOn"`
	// WaitingForKeys is true when a member has chat keys but not this chat's key yet: a device that has
	// the key encrypts it for them.
	WaitingForKeys bool `json:"waitingForKeys"`
}

// Member is a member of a chat.
type Member struct {
	UserID       string  `json:"userId"`
	Name         string  `json:"name"`
	IsAdmin      bool    `json:"isAdmin"`
	PhotoVersion int     `json:"photoVersion"`
	PublicKey    *string `json:"publicKey"`
	// HasKey is true when the chat's current key was encrypted for them.
	HasKey bool `json:"hasKey"`
}

// WrappedKey is a chat's key in one version, encrypted for the member who asks.
type WrappedKey struct {
	Version  int    `json:"version"`
	Envelope string `json:"envelope"`
}

// ConversationDetail is a chat with its members and the asking member's keys.
type ConversationDetail struct {
	Summary    Conversation `json:"summary"`
	KeyVersion int          `json:"keyVersion"`
	// NeedsRekey is true when someone left: the next device to write makes a new key first.
	NeedsRekey bool         `json:"needsRekey"`
	IsAdmin    bool         `json:"isAdmin"`
	Members    []Member     `json:"members"`
	Keys       []WrappedKey `json:"keys"`
}

// NewConversation starts a chat. The device chooses the id, because the keys it encrypts are bound to it.
type NewConversation struct {
	ID        string            `json:"id"`
	Kind      string            `json:"kind"`
	Name      *string           `json:"name"`
	MemberIDs []string          `json:"memberIds"`
	Keys      map[string]string `json:"keys"`
}

// KeysRequest brings keys for a chat. With the chat's current version: for members who have none yet.
// With the next version: a new key for every member, made after someone left.
type KeysRequest struct {
	Version   int               `json:"version"`
	Envelopes map[string]string `json:"envelopes"`
}

// Message is a message of a chat.
type Message struct {
	ID         string    `json:"id"`
	Seq        int64     `json:"seq"`
	Kind       string    `json:"kind"`
	SenderID   string    `json:"senderId"`
	SenderName string    `json:"senderName"`
	SentAt     time.Time `json:"sentAt"`
	KeyVersion int       `json:"keyVersion"`
	// Body is encrypted (IV, cipher text and tag, base64); empty when deleted or for a line of the portal.
	Body    string  `json:"body"`
	FileID  *string `json:"fileId"`
	Deleted bool    `json:"deleted"`
	// Event and Subject are for a line of the portal: what happened, and the name it is about.
	Event   *string `json:"event"`
	Subject *string `json:"subject"`
}

// Messages is a page of messages of a chat, oldest first.
type Messages struct {
	Messages   []Message `json:"messages"`
	HasEarlier bool      `json:"hasEarlier"`
	LastSeq    int64     `json:"lastSeq"`
	// Deleted lists messages that were deleted lately (the portal tells for fifteen minutes).
	Deleted []string `json:"deleted"`
}

// NewMessage is a new message, encrypted with the chat's key in KeyVersion. The device chooses the id,
// so a message sent twice arrives once.
type NewMessage struct {
	ID         string  `json:"id"`
	KeyVersion int     `json:"keyVersion"`
	Body       string  `json:"body"`
	FileID     *string `json:"fileId,omitempty"`
}

// StoredFile is a shared file that arrived on the portal.
type StoredFile struct {
	ID   string `json:"id"`
	Size int64  `json:"size"`
}

// Tokens is the answer of the portal's token endpoint.
type Tokens struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
}
