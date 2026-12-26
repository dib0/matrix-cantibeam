package cantibeam

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakePortal answers the chat calls the way the portal does (ChatService.cs in Cantibeam), as far as
// the bridge uses them. It keeps what it is given without reading it, like the real one.
type fakePortal struct {
	t      *testing.T
	server *httptest.Server

	lock    sync.Mutex
	members map[string]*fakeMember // by user id
	access  map[string]string      // access token -> user id
	refresh map[string]string      // refresh token -> user id
	codes   map[string]string      // authorisation code -> user id
	chats   map[string]*fakeChat
	files   map[string][]byte
	// expireAccess makes every access token refused once, to see the client get a new one.
	refreshes int
}

type fakeMember struct {
	id, name   string
	publicKey  string
	privateKey []byte
}

type fakeChat struct {
	id, kind, name string
	members        []string
	admins         map[string]bool
	keyVersion     int
	needsRekey     bool
	keys           map[int]map[string]string // version -> user id -> envelope
	messages       []Message
	deleted        []string
	read           map[string]int64
}

func newFakePortal(t *testing.T) *fakePortal {
	p := &fakePortal{
		t: t, members: map[string]*fakeMember{}, access: map[string]string{}, refresh: map[string]string{},
		codes: map[string]string{}, chats: map[string]*fakeChat{}, files: map[string][]byte{},
	}
	p.server = httptest.NewServer(http.HandlerFunc(p.serve))
	t.Cleanup(p.server.Close)
	return p
}

// member adds a member with chat keys and gives a session linked as them.
func (p *fakePortal) member(name string) *Session {
	p.t.Helper()
	pair, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		p.t.Fatal(err)
	}
	privateKey, err := x509.MarshalPKCS8PrivateKey(pair)
	if err != nil {
		p.t.Fatal(err)
	}
	m := &fakeMember{id: NewID(), name: name, publicKey: base64.StdEncoding.EncodeToString(pair.PublicKey().Bytes()), privateKey: privateKey}
	p.lock.Lock()
	p.members[m.id] = m
	token := "refresh-" + NewID()
	p.refresh[token] = m.id
	p.lock.Unlock()
	client, err := NewClient(p.server.URL, p.server.Client(), &memoryTokens{token: token})
	if err != nil {
		p.t.Fatal(err)
	}
	return NewSession(client, m.id, privateKey)
}

// group starts a group of the given sessions' members; the first one makes it.
func (p *fakePortal) group(name string, sessions ...*Session) string {
	p.t.Helper()
	id := NewID()
	key := NewConversationKey()
	request := &NewConversation{ID: id, Kind: KindGroup, Name: &name, Keys: map[string]string{}}
	for _, s := range sessions {
		p.lock.Lock()
		public := p.members[s.Me].publicKey
		p.lock.Unlock()
		envelope, err := WrapKey(key, public, id, 1)
		if err != nil {
			p.t.Fatal(err)
		}
		request.Keys[s.Me] = envelope
		if s != sessions[0] {
			request.MemberIDs = append(request.MemberIDs, s.Me)
		}
	}
	if _, err := sessions[0].Client.CreateConversation(context.Background(), request); err != nil {
		p.t.Fatal(err)
	}
	return id
}

type memoryTokens struct {
	lock  sync.Mutex
	token string
	saves int
}

func (m *memoryTokens) RefreshToken() string {
	m.lock.Lock()
	defer m.lock.Unlock()
	return m.token
}

func (m *memoryTokens) Save(_ context.Context, token string) error {
	m.lock.Lock()
	defer m.lock.Unlock()
	m.token = token
	m.saves++
	return nil
}

type refusal struct {
	status  int
	message string
}

func (p *fakePortal) serve(w http.ResponseWriter, r *http.Request) {
	p.lock.Lock()
	defer p.lock.Unlock()
	if r.URL.Path == "/oauth/token" {
		p.token(w, r)
		return
	}
	path, ok := strings.CutPrefix(r.URL.Path, "/api/v1/member/")
	if !ok {
		http.NotFound(w, r)
		return
	}
	user, ok := p.access[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
	if !ok {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodDelete && r.Header.Get("Content-Type") == "" {
		// The firewall in front of the real portal blocks a body without a type.
		w.WriteHeader(http.StatusForbidden)
		return
	}
	body, _ := io.ReadAll(r.Body)
	answer, failed := p.call(user, r.Method, strings.Split(path, "/"), r.URL.Query().Get("after"), r.URL.Query().Get("before"), body)
	switch {
	case failed != nil:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(failed.status)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": failed.message})
	case answer == nil:
		w.WriteHeader(http.StatusNoContent)
	default:
		if raw, isRaw := answer.([]byte); isRaw {
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(raw)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(answer)
	}
}

func (p *fakePortal) token(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	if r.Form.Get("client_id") != ClientID {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var user string
	var ok bool
	switch r.Form.Get("grant_type") {
	case "refresh_token":
		user, ok = p.refresh[r.Form.Get("refresh_token")]
		delete(p.refresh, r.Form.Get("refresh_token"))
		p.refreshes++
	case "authorization_code":
		user, ok = p.codes[r.Form.Get("code")]
		delete(p.codes, r.Form.Get("code"))
		ok = ok && r.Form.Get("redirect_uri") == RedirectURI && len(r.Form.Get("code_verifier")) == 43
	}
	if !ok {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	for token, owner := range p.access {
		if owner == user {
			delete(p.access, token) // Only the newest pair is valid.
		}
	}
	tokens := Tokens{AccessToken: "access-" + NewID(), TokenType: "Bearer", ExpiresIn: 3600, RefreshToken: "refresh-" + NewID()}
	p.access[tokens.AccessToken] = user
	p.refresh[tokens.RefreshToken] = user
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(tokens)
}

var notFound = &refusal{http.StatusNotFound, "This could not be found."}

func (p *fakePortal) call(user, method string, path []string, after, before string, body []byte) (any, *refusal) {
	if path[0] == "link" && method == http.MethodDelete {
		for token, owner := range p.access {
			if owner == user {
				delete(p.access, token)
			}
		}
		for token, owner := range p.refresh {
			if owner == user {
				delete(p.refresh, token)
			}
		}
		return nil, nil
	}
	if path[0] != "chat" || len(path) < 2 {
		return nil, notFound
	}
	switch path[1] {
	case "me":
		m := p.members[user]
		return Account{UserID: m.id, Name: m.name, MaxFileBytes: 1 << 20, FileDays: 90, Identity: &Identity{PublicKey: m.publicKey}}, nil
	case "choices":
		var people []Person
		for _, m := range p.members {
			if m.id != user {
				people = append(people, Person{ID: m.id, Name: m.name, PublicKey: &m.publicKey})
			}
		}
		return Choices{People: people}, nil
	case "files":
		if data, ok := p.files[path[2]]; ok {
			return data, nil
		}
		return nil, notFound
	case "messages":
		for _, c := range p.chats {
			for i := range c.messages {
				if c.messages[i].ID == path[2] {
					if c.messages[i].SenderID != user && !c.admins[user] {
						return nil, &refusal{http.StatusForbidden, "You may not do this."}
					}
					c.messages[i].Deleted, c.messages[i].Body = true, ""
					c.deleted = append(c.deleted, path[2])
					return nil, nil
				}
			}
		}
		return nil, notFound
	case "conversations":
		return p.conversations(user, method, path[2:], after, before, body)
	}
	return nil, notFound
}

func (p *fakePortal) conversations(user, method string, path []string, after, before string, body []byte) (any, *refusal) {
	if len(path) == 0 {
		if method == http.MethodPost {
			return p.create(user, body)
		}
		list := []Conversation{}
		for _, c := range p.chats {
			if c.has(user) {
				list = append(list, p.summary(c, user))
			}
		}
		return list, nil
	}
	c := p.chats[path[0]]
	if c == nil || !c.has(user) {
		return nil, notFound
	}
	if len(path) == 1 {
		if method == http.MethodPatch {
			var request struct{ Name string }
			_ = json.Unmarshal(body, &request)
			c.name = request.Name
			p.system(c, user, EventRenamed, request.Name)
		}
		return p.detail(c, user), nil
	}
	switch path[1] {
	case "members": // DELETE .../members/{id}: remove, or leave
		if path[2] != user && !c.admins[user] {
			return nil, &refusal{http.StatusForbidden, "You may not do this."}
		}
		for i, id := range c.members {
			if id == path[2] {
				c.members = append(c.members[:i], c.members[i+1:]...)
			}
		}
		c.needsRekey = true
		event := EventRemoved
		if path[2] == user {
			event = EventLeft
		}
		p.system(c, user, event, p.members[path[2]].name)
		return nil, nil
	case "keys":
		var request KeysRequest
		_ = json.Unmarshal(body, &request)
		switch request.Version {
		case c.keyVersion + 1:
			if _, own := request.Envelopes[user]; !own {
				return nil, &refusal{http.StatusBadRequest, "These chat keys cannot be used."}
			}
			c.keyVersion, c.needsRekey = request.Version, false
			c.keys[request.Version] = map[string]string{}
			p.system(c, user, EventNewKeys, "")
		case c.keyVersion:
		default:
			return nil, &refusal{http.StatusConflict, "This chat changed in the meantime. Try again."}
		}
		for id, envelope := range request.Envelopes {
			if _, have := c.keys[request.Version][id]; !have && c.has(id) {
				c.keys[request.Version][id] = envelope
			}
		}
		return p.detail(c, user), nil
	case "messages":
		if method == http.MethodPost {
			return p.send(c, user, body)
		}
		return p.page(c, after, before), nil
	case "read":
		var request struct{ Seq int64 }
		_ = json.Unmarshal(body, &request)
		c.read[user] = min(max(request.Seq, c.read[user]), int64(len(c.messages)))
		return nil, nil
	case "files":
		id := NewID()
		p.files[id] = body
		return StoredFile{ID: id, Size: int64(len(body))}, nil
	}
	return nil, notFound
}

func (p *fakePortal) create(user string, body []byte) (any, *refusal) {
	var request NewConversation
	_ = json.Unmarshal(body, &request)
	if request.Kind == KindDirect {
		for _, c := range p.chats {
			if c.kind == KindDirect && c.has(user) && c.has(request.MemberIDs[0]) {
				return p.detail(c, user), nil
			}
		}
	}
	c := &fakeChat{
		id: request.ID, kind: request.Kind, members: append([]string{user}, request.MemberIDs...), admins: map[string]bool{},
		keyVersion: 1, keys: map[int]map[string]string{1: request.Keys}, read: map[string]int64{},
	}
	if request.Kind == KindGroup {
		c.name, c.admins[user] = *request.Name, true
	}
	p.chats[c.id] = c
	p.system(c, user, EventCreated, "")
	return p.detail(c, user), nil
}

func (p *fakePortal) send(c *fakeChat, user string, body []byte) (any, *refusal) {
	var request NewMessage
	_ = json.Unmarshal(body, &request)
	for _, sent := range c.messages {
		if sent.ID == request.ID {
			return sent, nil // The same message again, after a lost answer.
		}
	}
	if c.needsRekey || request.KeyVersion != c.keyVersion {
		return nil, &refusal{http.StatusConflict, "This chat changed in the meantime. Try again."}
	}
	message := Message{
		ID: request.ID, Seq: int64(len(c.messages) + 1), Kind: KindText, SenderID: user, SenderName: p.members[user].name,
		SentAt: time.Now().UTC(), KeyVersion: request.KeyVersion, Body: request.Body, FileID: request.FileID,
	}
	c.messages = append(c.messages, message)
	c.read[user] = message.Seq
	return message, nil
}

func (p *fakePortal) system(c *fakeChat, user, event, subject string) {
	c.messages = append(c.messages, Message{
		ID: NewID(), Seq: int64(len(c.messages) + 1), Kind: KindSystem, SenderID: user, SenderName: p.members[user].name,
		SentAt: time.Now().UTC(), KeyVersion: c.keyVersion, Event: &event, Subject: &subject,
	})
}

func (p *fakePortal) page(c *fakeChat, after, before string) Messages {
	page := Messages{Messages: []Message{}, LastSeq: int64(len(c.messages)), Deleted: append([]string{}, c.deleted...)}
	if after != "" {
		from, _ := strconv.Atoi(after)
		page.Messages = append(page.Messages, c.messages[min(from, len(c.messages)):min(from+PageSize, len(c.messages))]...)
	} else {
		until := len(c.messages)
		if before != "" {
			seq, _ := strconv.Atoi(before)
			until = max(0, min(seq-1, until))
		}
		page.Messages = append(page.Messages, c.messages[max(0, until-PageSize):until]...)
	}
	page.HasEarlier = len(page.Messages) > 0 && page.Messages[0].Seq > 1
	return page
}

func (c *fakeChat) has(user string) bool {
	for _, id := range c.members {
		if id == user {
			return true
		}
	}
	return false
}

func (p *fakePortal) summary(c *fakeChat, user string) Conversation {
	s := Conversation{ID: c.id, Kind: c.kind, Name: c.name, LastSeq: int64(len(c.messages)), Unread: int(int64(len(c.messages)) - c.read[user])}
	if len(c.messages) > 0 {
		s.LastMessageAt = c.messages[len(c.messages)-1].SentAt
	}
	for _, id := range c.members {
		if c.kind == KindDirect && id != user {
			s.Name, s.OtherUserID = p.members[id].name, &id
		}
		if _, has := c.keys[c.keyVersion][id]; !has && !c.needsRekey {
			s.WaitingForKeys = true
		}
	}
	return s
}

func (p *fakePortal) detail(c *fakeChat, user string) ConversationDetail {
	d := ConversationDetail{Summary: p.summary(c, user), KeyVersion: c.keyVersion, NeedsRekey: c.needsRekey, IsAdmin: c.admins[user], Keys: []WrappedKey{}}
	for _, id := range c.members {
		m := p.members[id]
		_, has := c.keys[c.keyVersion][id]
		d.Members = append(d.Members, Member{UserID: id, Name: m.name, IsAdmin: c.admins[id], PublicKey: &m.publicKey, HasKey: has})
	}
	for version := 1; version <= c.keyVersion; version++ {
		if envelope, has := c.keys[version][user]; has {
			d.Keys = append(d.Keys, WrappedKey{Version: version, Envelope: envelope})
		}
	}
	return d
}

// expire makes every access token unknown, as when it ran out.
func (p *fakePortal) expire() {
	p.lock.Lock()
	defer p.lock.Unlock()
	p.access = map[string]string{}
}

// code gives an authorisation code for the member, as the consent page would after approval.
func (p *fakePortal) code(user string) string {
	p.lock.Lock()
	defer p.lock.Unlock()
	code := fmt.Sprintf("code-%s", NewID())
	p.codes[code] = user
	return code
}
