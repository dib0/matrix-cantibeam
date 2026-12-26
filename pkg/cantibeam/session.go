package cantibeam

import (
	"context"
	"errors"
	"sync"
	"time"
)

// ErrNoKey means the chat's key was not given to this member (yet): another member's device has to
// encrypt it for them first.
var ErrNoKey = errors.New("cantibeam: this chat's key was not shared with you yet")

// How often a chat's key is offered to members who wait for it.
const shareInterval = time.Minute

// Session is the chat as one member's device sees it. Messages are encrypted and decrypted here; the
// portal only ever gets what this type encrypted. Like every device of a member, it also does its part
// in passing a chat's key on: to members who have none yet, and as a new key after someone left.
type Session struct {
	Client *Client
	// Me is the member's id.
	Me string

	privateKey []byte

	lock  sync.Mutex
	chats map[string]*chat
}

type chat struct {
	lock   sync.Mutex
	detail *ConversationDetail
	keys   map[int][]byte
	shared time.Time
}

// NewSession makes a session for the member me, whose private key (PKCS #8) was opened with the chat
// password.
func NewSession(client *Client, me string, privateKey []byte) *Session {
	return &Session{Client: client, Me: me, privateKey: privateKey, chats: map[string]*chat{}}
}

func (s *Session) chat(id string) *chat {
	s.lock.Lock()
	defer s.lock.Unlock()
	found := s.chats[id]
	if found == nil {
		found = &chat{keys: map[int][]byte{}}
		s.chats[id] = found
	}
	return found
}

// Forget drops what is kept of a chat that is gone.
func (s *Session) Forget(id string) {
	s.lock.Lock()
	defer s.lock.Unlock()
	delete(s.chats, id)
}

// Detail gives a chat's members and name as last read; it is read from the portal when not known yet.
func (s *Session) Detail(ctx context.Context, id string) (*ConversationDetail, error) {
	c := s.chat(id)
	c.lock.Lock()
	defer c.lock.Unlock()
	if c.detail != nil {
		return c.detail, nil
	}
	return s.refresh(ctx, id, c, false)
}

// Refresh reads a chat's members and keys again, and gives the chat's key to members who have chat keys
// but not this chat's key yet (new in it, or with a new chat password).
func (s *Session) Refresh(ctx context.Context, id string) (*ConversationDetail, error) {
	c := s.chat(id)
	c.lock.Lock()
	defer c.lock.Unlock()
	return s.refresh(ctx, id, c, true)
}

// ShareKeys does what Refresh does for a chat with members who wait for its key, at most once a minute:
// it may be this member who waits.
func (s *Session) ShareKeys(ctx context.Context, id string) error {
	c := s.chat(id)
	c.lock.Lock()
	defer c.lock.Unlock()
	if time.Since(c.shared) < shareInterval {
		return nil
	}
	_, err := s.refresh(ctx, id, c, true)
	return err
}

func (s *Session) refresh(ctx context.Context, id string, c *chat, share bool) (*ConversationDetail, error) {
	detail, err := s.Client.Conversation(ctx, id)
	if err != nil {
		return nil, err
	}
	s.unwrap(id, c, detail)
	if !share {
		return detail, nil
	}
	c.shared = time.Now()
	key, haveKey := c.keys[detail.KeyVersion]
	if detail.NeedsRekey || !haveKey {
		return detail, nil
	}
	envelopes := map[string]string{}
	for _, member := range detail.Members {
		if member.HasKey || member.PublicKey == nil {
			continue
		}
		if envelope, wrapErr := WrapKey(key, *member.PublicKey, id, detail.KeyVersion); wrapErr == nil {
			envelopes[member.UserID] = envelope
		}
	}
	if len(envelopes) == 0 {
		return detail, nil
	}
	updated, err := s.Client.PutKeys(ctx, id, &KeysRequest{Version: detail.KeyVersion, Envelopes: envelopes})
	if err != nil {
		if Is(err, Changed) || Is(err, Refused) {
			return detail, nil // Another member's device did it, or will.
		}
		return detail, err
	}
	s.unwrap(id, c, updated)
	return updated, nil
}

func (s *Session) unwrap(id string, c *chat, detail *ConversationDetail) {
	c.detail = detail
	for _, wrapped := range detail.Keys {
		if _, known := c.keys[wrapped.Version]; known {
			continue
		}
		if key, err := UnwrapKey(wrapped.Envelope, s.privateKey, id, wrapped.Version); err == nil {
			c.keys[wrapped.Version] = key
		}
	}
}

// Open reads what a message says. It fails with ErrNoKey when this member does not have the key the
// message was written with, and with ErrWrongKey when the message does not open with it.
func (s *Session) Open(ctx context.Context, id string, message *Message) (*Content, error) {
	c := s.chat(id)
	c.lock.Lock()
	defer c.lock.Unlock()
	key, ok := c.keys[message.KeyVersion]
	if !ok {
		// The key may have come since the chat was last read.
		if _, err := s.refresh(ctx, id, c, false); err != nil {
			return nil, err
		}
		if key, ok = c.keys[message.KeyVersion]; !ok {
			return nil, ErrNoKey
		}
	}
	return Decrypt(key, id, message)
}

// Send encrypts and sends a message under the id messageID. After someone left, a new key is made first.
func (s *Session) Send(ctx context.Context, id, messageID string, content *Content) (*Message, error) {
	c := s.chat(id)
	c.lock.Lock()
	defer c.lock.Unlock()
	if c.detail == nil {
		if _, err := s.refresh(ctx, id, c, false); err != nil {
			return nil, err
		}
	}
	for attempt := 0; attempt < 5; attempt++ {
		if c.detail.NeedsRekey {
			if err := s.rekey(ctx, id, c); err != nil {
				return nil, err
			}
		}
		version := c.detail.KeyVersion
		key, ok := c.keys[version]
		if !ok && attempt == 0 {
			// The key may have come since the chat was last read.
			if _, err := s.refresh(ctx, id, c, false); err != nil {
				return nil, err
			}
			continue
		}
		if !ok {
			return nil, ErrNoKey
		}
		body, err := Encrypt(key, id, version, s.Me, content)
		if err != nil {
			return nil, err
		}
		message := &NewMessage{ID: messageID, KeyVersion: version, Body: body}
		if content.File != nil {
			message.FileID = &content.File.ID
		}
		sent, err := s.Client.Send(ctx, id, message)
		if err == nil {
			return sent, nil
		}
		if !Is(err, Changed) {
			return nil, err
		}
		// The chat's key changed: encrypt again with the new one.
		if _, err = s.refresh(ctx, id, c, false); err != nil {
			return nil, err
		}
	}
	return nil, &Error{Failure: Changed, Message: "The chat's key kept changing. Try again."}
}

func (s *Session) rekey(ctx context.Context, id string, c *chat) error {
	key := NewConversationKey()
	version := c.detail.KeyVersion + 1
	envelopes := map[string]string{}
	for _, member := range c.detail.Members {
		if member.PublicKey == nil {
			continue
		}
		envelope, err := WrapKey(key, *member.PublicKey, id, version)
		if err != nil {
			return err
		}
		envelopes[member.UserID] = envelope
	}
	updated, err := s.Client.PutKeys(ctx, id, &KeysRequest{Version: version, Envelopes: envelopes})
	if err != nil {
		if Is(err, Changed) || Is(err, Refused) {
			// Another member's device was first.
			_, err = s.refresh(ctx, id, c, false)
		}
		return err
	}
	s.unwrap(id, c, updated)
	return nil
}

// SendFile encrypts a file, uploads it and sends the message that holds its key. The caption may be empty.
func (s *Session) SendFile(ctx context.Context, id, messageID, name, contentType string, data []byte, caption string) (*Message, error) {
	cipherText, key, iv, err := EncryptFile(data)
	if err != nil {
		return nil, err
	}
	stored, err := s.Client.UploadFile(ctx, id, cipherText)
	if err != nil {
		return nil, err
	}
	return s.Send(ctx, id, messageID, &Content{
		Text: caption,
		File: &Attachment{ID: stored.ID, Name: name, Type: contentType, Size: int64(len(data)), Key: key, IV: iv},
	})
}

// File reads a shared file and decrypts it. A Refused failure means the portal no longer has it.
func (s *Session) File(ctx context.Context, file *Attachment, limit int64) ([]byte, error) {
	cipherText, err := s.Client.DownloadFile(ctx, file.ID, limit+tagBytes)
	if err != nil {
		return nil, err
	}
	return DecryptFile(cipherText, file.Key, file.IV)
}

// StartDirect starts the chat with one other member (or gives the one there is). The other member must
// be among people, which is where their public key comes from.
func (s *Session) StartDirect(ctx context.Context, other *Person) (*ConversationDetail, error) {
	mine, err := PublicKeyOf(s.privateKey)
	if err != nil {
		return nil, err
	}
	id := NewID()
	key := NewConversationKey()
	envelopes := map[string]string{}
	if envelopes[s.Me], err = WrapKey(key, mine, id, 1); err != nil {
		return nil, err
	}
	if other.PublicKey != nil {
		if envelope, wrapErr := WrapKey(key, *other.PublicKey, id, 1); wrapErr == nil {
			envelopes[other.ID] = envelope
		}
	}
	detail, err := s.Client.CreateConversation(ctx, &NewConversation{ID: id, Kind: KindDirect, MemberIDs: []string{other.ID}, Keys: envelopes})
	if err != nil {
		return nil, err
	}
	c := s.chat(detail.Summary.ID)
	c.lock.Lock()
	defer c.lock.Unlock()
	s.unwrap(detail.Summary.ID, c, detail)
	return detail, nil
}
