package cantibeam

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	// ClientID is the fixed OAuth client of a Matrix bridge on the portal.
	ClientID = "cantibeam-bridge"
	// RedirectURI tells the portal to show the code on its own page instead of sending the browser
	// somewhere: a bridge has no address a browser could go to.
	RedirectURI = "urn:ietf:wg:oauth:2.0:oob"

	apiPath = "api/v1/member/"
	// The most of an answer that is read into memory when it is not a file.
	maxAnswerBytes = 8 << 20
)

// Failure says why a portal call did not work.
type Failure int

const (
	// Unreachable: the portal could not be reached or had a problem of its own. Try again later.
	Unreachable Failure = iota
	// Unlinked: the link was removed (on the portal, or the token was refused). Sign in again.
	Unlinked
	// Refused: the portal refused the request (not found, not allowed, invalid).
	Refused
	// Changed: the request was refused because something changed in between, such as the chat's key.
	Changed
)

// Error is a portal call that did not work.
type Error struct {
	Failure Failure
	// Status is the HTTP status of the answer, or 0 without one.
	Status  int
	Message string
	Cause   error
}

func (e *Error) Error() string { return e.Message }

func (e *Error) Unwrap() error { return e.Cause }

// FailureOf gives the reason err is a failed portal call, and false when it is something else.
func FailureOf(err error) (Failure, bool) {
	var failed *Error
	if errors.As(err, &failed) {
		return failed.Failure, true
	}
	return 0, false
}

// Is reports whether err is a portal call that failed for the given reason.
func Is(err error, failure Failure) bool {
	found, ok := FailureOf(err)
	return ok && found == failure
}

// TokenStore keeps the refresh token. They rotate at every use, so Save must have stored the new one
// before it returns: a token that is lost ends the link.
type TokenStore interface {
	// RefreshToken gives the stored token, or "" when there is no link.
	RefreshToken() string
	// Save stores a new token, or "" to forget the link.
	Save(ctx context.Context, refreshToken string) error
}

// Client is a member's side of the portal's chat API. It keeps a short-lived access token in memory and
// gets a new one with the stored refresh token when needed.
type Client struct {
	portal *url.URL
	http   *http.Client
	tokens TokenStore

	lock          sync.Mutex
	accessToken   string
	accessExpires time.Time
}

// NewClient makes a client for the portal at the given address.
func NewClient(portal string, httpClient *http.Client, tokens TokenStore) (*Client, error) {
	parsed, err := ParsePortal(portal)
	if err != nil {
		return nil, err
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 2 * time.Minute}
	}
	return &Client{portal: parsed, http: httpClient, tokens: tokens}, nil
}

// ParsePortal reads a portal address as someone would type it: https is assumed without a scheme, and
// the result ends in a slash.
func ParsePortal(text string) (*url.URL, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, errors.New("the portal address is empty")
	}
	if !strings.Contains(text, "://") {
		text = "https://" + text
	}
	parsed, err := url.Parse(text)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.RawQuery != "" || parsed.User != nil {
		return nil, errors.New("the portal address must be an http or https address without query")
	}
	parsed.Fragment = ""
	if !strings.HasSuffix(parsed.Path, "/") {
		parsed.Path += "/"
	}
	return parsed, nil
}

// Portal gives the portal's address, ending in a slash.
func (c *Client) Portal() string { return c.portal.String() }

// Accept takes the tokens of a new link and stores its refresh token.
func (c *Client) Accept(ctx context.Context, tokens *Tokens) error {
	c.lock.Lock()
	defer c.lock.Unlock()
	return c.keep(ctx, tokens)
}

func (c *Client) keep(ctx context.Context, tokens *Tokens) error {
	c.accessToken = tokens.AccessToken
	c.accessExpires = time.Now().Add(time.Duration(max(0, tokens.ExpiresIn-60)) * time.Second)
	// The portal has used up the old token: the new one is kept even when the caller is leaving.
	return c.tokens.Save(context.WithoutCancel(ctx), tokens.RefreshToken)
}

// Unlink removes the link on the portal and forgets the token here, also when the portal cannot be reached.
func (c *Client) Unlink(ctx context.Context) {
	if c.tokens.RefreshToken() != "" {
		_ = c.do(ctx, http.MethodDelete, "link", nil, "", nil)
	}
	c.lock.Lock()
	defer c.lock.Unlock()
	c.accessToken = ""
	_ = c.tokens.Save(context.WithoutCancel(ctx), "")
}

// Account reads who uses the chat, their keys and the portal's limits.
func (c *Client) Account(ctx context.Context) (*Account, error) {
	return get[Account](ctx, c, "chat/me")
}

// Choices lists everyone a chat can be started with.
func (c *Client) Choices(ctx context.Context) (*Choices, error) {
	return get[Choices](ctx, c, "chat/choices")
}

// Conversations lists the member's chats.
func (c *Client) Conversations(ctx context.Context) ([]Conversation, error) {
	list, err := get[[]Conversation](ctx, c, "chat/conversations")
	if err != nil {
		return nil, err
	}
	return *list, nil
}

// Conversation reads a chat with its members and the member's keys.
func (c *Client) Conversation(ctx context.Context, id string) (*ConversationDetail, error) {
	return get[ConversationDetail](ctx, c, "chat/conversations/"+id)
}

// CreateConversation starts a chat. Two members only ever have one chat together: asking again gives it back.
func (c *Client) CreateConversation(ctx context.Context, request *NewConversation) (*ConversationDetail, error) {
	return send[ConversationDetail](ctx, c, http.MethodPost, "chat/conversations", request)
}

// RenameConversation gives a group a new name.
func (c *Client) RenameConversation(ctx context.Context, id, name string) (*ConversationDetail, error) {
	return send[ConversationDetail](ctx, c, http.MethodPatch, "chat/conversations/"+id, map[string]string{"name": name})
}

// RemoveMember removes a member from a group, or (with the member's own id) leaves it.
func (c *Client) RemoveMember(ctx context.Context, id, memberID string) error {
	return c.do(ctx, http.MethodDelete, "chat/conversations/"+id+"/members/"+memberID, nil, "", nil)
}

// PutKeys brings keys for a chat (see KeysRequest).
func (c *Client) PutKeys(ctx context.Context, id string, request *KeysRequest) (*ConversationDetail, error) {
	return send[ConversationDetail](ctx, c, http.MethodPost, "chat/conversations/"+id+"/keys", request)
}

// MessagesAfter reads the messages after seq, oldest first, at most PageSize.
func (c *Client) MessagesAfter(ctx context.Context, id string, seq int64) (*Messages, error) {
	return get[Messages](ctx, c, fmt.Sprintf("chat/conversations/%s/messages?after=%d", id, seq))
}

// MessagesBefore reads the page of messages before seq, oldest first.
func (c *Client) MessagesBefore(ctx context.Context, id string, seq int64) (*Messages, error) {
	return get[Messages](ctx, c, fmt.Sprintf("chat/conversations/%s/messages?before=%d", id, seq))
}

// LatestMessages reads the newest page of messages, oldest first.
func (c *Client) LatestMessages(ctx context.Context, id string) (*Messages, error) {
	return get[Messages](ctx, c, "chat/conversations/"+id+"/messages")
}

// Send sends a message. A Changed failure means the chat's key changed and the message must be
// encrypted again.
func (c *Client) Send(ctx context.Context, id string, message *NewMessage) (*Message, error) {
	return send[Message](ctx, c, http.MethodPost, "chat/conversations/"+id+"/messages", message)
}

// MarkRead tells the portal the newest message the member has seen.
func (c *Client) MarkRead(ctx context.Context, id string, seq int64) error {
	return c.do(ctx, http.MethodPost, "chat/conversations/"+id+"/read", jsonBody(map[string]int64{"seq": seq}), "application/json", nil)
}

// DeleteMessage deletes one of the member's own messages.
func (c *Client) DeleteMessage(ctx context.Context, messageID string) error {
	return c.do(ctx, http.MethodDelete, "chat/messages/"+messageID, nil, "", nil)
}

// UploadFile uploads a file that is already encrypted, to send in a message next.
func (c *Client) UploadFile(ctx context.Context, id string, cipherText []byte) (*StoredFile, error) {
	var stored StoredFile
	err := c.do(ctx, http.MethodPost, "chat/conversations/"+id+"/files", cipherText, "application/octet-stream", func(response *http.Response) error {
		return readJSON(response, &stored)
	})
	return &stored, err
}

// DownloadFile reads the encrypted content of a shared file, at most limit bytes. A Refused failure
// means the portal no longer has it.
func (c *Client) DownloadFile(ctx context.Context, fileID string, limit int64) ([]byte, error) {
	var data []byte
	err := c.do(ctx, http.MethodGet, "chat/files/"+fileID, nil, "", func(response *http.Response) (err error) {
		data, err = readLimited(response.Body, limit)
		return err
	})
	return data, err
}

// Photo reads a member's profile photo with its content type. A Refused failure means there is none.
func (c *Client) Photo(ctx context.Context, userID string, version int) (data []byte, contentType string, err error) {
	err = c.do(ctx, http.MethodGet, fmt.Sprintf("chat/photo/%s?v=%d", userID, version), nil, "", func(response *http.Response) (err error) {
		contentType = response.Header.Get("Content-Type")
		data, err = readLimited(response.Body, maxAnswerBytes)
		return err
	})
	return data, contentType, err
}

// NewID makes an id for a new chat or message.
func NewID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func get[T any](ctx context.Context, c *Client, path string) (*T, error) {
	var answer T
	err := c.do(ctx, http.MethodGet, path, nil, "", func(response *http.Response) error {
		return readJSON(response, &answer)
	})
	return &answer, err
}

func send[T any](ctx context.Context, c *Client, method, path string, request any) (*T, error) {
	var answer T
	err := c.do(ctx, method, path, jsonBody(request), "application/json", func(response *http.Response) error {
		return readJSON(response, &answer)
	})
	return &answer, err
}

func jsonBody(value any) []byte {
	body, err := json.Marshal(value)
	if err != nil {
		panic(err) // Only the package's own request types come here.
	}
	return body
}

func readJSON(response *http.Response, into any) error {
	data, err := readLimited(response.Body, maxAnswerBytes)
	if err != nil {
		return err
	}
	if err = json.Unmarshal(data, into); err != nil {
		return &Error{Failure: Unreachable, Status: response.StatusCode, Message: "The portal sent an answer that could not be read.", Cause: err}
	}
	return nil
}

func readLimited(body io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, &Error{Failure: Unreachable, Message: "The portal's answer broke off.", Cause: err}
	}
	if int64(len(data)) > limit {
		return nil, &Error{Failure: Refused, Message: "The portal's answer is too large."}
	}
	return data, nil
}

// do sends a request with a valid access token; after a 401 it gets a new token once and tries again.
func (c *Client) do(ctx context.Context, method, path string, body []byte, contentType string, read func(*http.Response) error) error {
	for attempt := 0; ; attempt++ {
		token, err := c.token(ctx, attempt > 0)
		if err != nil {
			return err
		}
		request, err := http.NewRequestWithContext(ctx, method, c.portal.String()+apiPath+path, bytes.NewReader(body))
		if err != nil {
			return err
		}
		request.Header.Set("Authorization", "Bearer "+token)
		if contentType != "" {
			// Always named: a firewall in front of the portal reads an untyped body as a web form.
			request.Header.Set("Content-Type", contentType)
		}
		retry, err := c.answer(request, attempt, read)
		if !retry {
			return err
		}
	}
}

func (c *Client) answer(request *http.Request, attempt int, read func(*http.Response) error) (retry bool, err error) {
	response, err := c.http.Do(request)
	if err != nil {
		if ctxErr := request.Context().Err(); ctxErr != nil {
			return false, ctxErr
		}
		return false, &Error{Failure: Unreachable, Message: "The portal could not be reached.", Cause: err}
	}
	defer response.Body.Close()
	switch {
	case response.StatusCode == http.StatusUnauthorized && attempt == 0:
		return true, nil
	case response.StatusCode == http.StatusUnauthorized:
		return false, &Error{Failure: Unlinked, Status: response.StatusCode, Message: "The portal no longer accepts this bridge."}
	case response.StatusCode >= 500:
		return false, &Error{Failure: Unreachable, Status: response.StatusCode, Message: fmt.Sprintf("The portal had a problem (%d).", response.StatusCode)}
	case response.StatusCode >= 300:
		detail, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		failure := Refused
		if response.StatusCode == http.StatusConflict {
			failure = Changed
		}
		message := reason(string(detail))
		if message == "" {
			message = fmt.Sprintf("The portal refused the request (%d).", response.StatusCode)
		}
		return false, &Error{Failure: failure, Status: response.StatusCode, Message: message}
	case read == nil:
		return false, nil
	default:
		return false, read(response)
	}
}

// reason finds the portal's reason for a refusal: plain text, or the message of its error answer. Empty
// when the answer holds none a person could read (nothing, a page, something long).
func reason(detail string) string {
	text := strings.TrimSpace(detail)
	if text == "" || strings.HasPrefix(text, "<") {
		return ""
	}
	if strings.HasPrefix(text, "{") {
		var failed struct {
			Message string `json:"message"`
		}
		if json.Unmarshal([]byte(text), &failed) != nil {
			return ""
		}
		text = strings.TrimSpace(failed.Message)
	}
	text = strings.Trim(text, `"`)
	if len(text) > 300 {
		return ""
	}
	return text
}

func (c *Client) token(ctx context.Context, forceRefresh bool) (string, error) {
	c.lock.Lock()
	defer c.lock.Unlock()
	if !forceRefresh && c.accessToken != "" && time.Now().Before(c.accessExpires) {
		return c.accessToken, nil
	}
	refresh := c.tokens.RefreshToken()
	if refresh == "" {
		return "", &Error{Failure: Unlinked, Message: "This bridge is not linked to the portal."}
	}
	tokens, status, err := postToken(ctx, c.http, c.portal, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refresh},
		"client_id":     {ClientID},
	})
	if err != nil {
		if status == http.StatusBadRequest || status == http.StatusUnauthorized {
			// The refresh token was refused: the link was removed. Forget it.
			c.accessToken = ""
			_ = c.tokens.Save(context.WithoutCancel(ctx), "")
			return "", &Error{Failure: Unlinked, Status: status, Message: "The link with the portal was removed."}
		}
		return "", err
	}
	if err = c.keep(ctx, tokens); err != nil {
		return "", &Error{Failure: Unreachable, Message: "The new token could not be stored.", Cause: err}
	}
	return c.accessToken, nil
}

func postToken(ctx context.Context, httpClient *http.Client, portal *url.URL, form url.Values) (*Tokens, int, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, portal.String()+"oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, 0, err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := httpClient.Do(request)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, 0, ctxErr
		}
		return nil, 0, &Error{Failure: Unreachable, Message: "The portal could not be reached.", Cause: err}
	}
	defer response.Body.Close()
	if response.StatusCode >= 500 {
		return nil, response.StatusCode, &Error{Failure: Unreachable, Status: response.StatusCode, Message: fmt.Sprintf("The portal had a problem (%d).", response.StatusCode)}
	}
	if response.StatusCode != http.StatusOK {
		return nil, response.StatusCode, &Error{Failure: Refused, Status: response.StatusCode, Message: fmt.Sprintf("The portal refused (%d).", response.StatusCode)}
	}
	var tokens Tokens
	if err = readJSON(response, &tokens); err != nil {
		return nil, response.StatusCode, err
	}
	if tokens.AccessToken == "" || tokens.RefreshToken == "" {
		return nil, response.StatusCode, &Error{Failure: Unreachable, Status: response.StatusCode, Message: "The portal sent an answer that could not be read."}
	}
	return &tokens, response.StatusCode, nil
}
