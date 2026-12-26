package cantibeam

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"testing"
	"time"
)

// TestAgainstPortal does what the bridge does against a real Cantibeam Portal. It is skipped unless the
// environment names one:
//
//	CANTIBEAM_TEST_PORTAL    the portal's address
//	CANTIBEAM_TEST_CODE      a code the consent page showed for a bridge
//	CANTIBEAM_TEST_VERIFIER  the PKCE verifier that code was asked with
//	CANTIBEAM_TEST_PASSWORD  the member's chat password
//
// It expects a group called "Band" in which another member wrote "Hello from Mark" and shared a file
// "notes.txt" with the text "file from Mark" (the portal's own test suite can set that up and run this).
func TestAgainstPortal(t *testing.T) {
	address := os.Getenv("CANTIBEAM_TEST_PORTAL")
	if address == "" {
		t.Skip("no portal to test against")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	parsed, err := ParsePortal(address)
	must(err)
	attempt := &LinkAttempt{portal: parsed, verifier: os.Getenv("CANTIBEAM_TEST_VERIFIER")}
	tokens, err := attempt.Complete(ctx, http.DefaultClient, os.Getenv("CANTIBEAM_TEST_CODE"))
	must(err)
	store := &memoryTokens{}
	client, err := NewClient(address, http.DefaultClient, store)
	must(err)
	must(client.Accept(ctx, tokens))

	account, err := client.Account(ctx)
	must(err)
	if account.Identity == nil || account.UserID == "" || account.Name == "" || account.MaxFileBytes <= 0 {
		t.Fatalf("the account is incomplete: %+v", account)
	}
	if _, err = Unlock(account.Identity, "not the password"); err != ErrWrongKey {
		t.Fatalf("a wrong password gave %v", err)
	}
	privateKey, err := Unlock(account.Identity, os.Getenv("CANTIBEAM_TEST_PASSWORD"))
	must(err)
	if public, _ := PublicKeyOf(privateKey); public != account.Identity.PublicKey {
		t.Fatal("the opened key is not the member's")
	}
	session := NewSession(client, account.UserID, privateKey)

	// The token is refreshed like any app's.
	client.lock.Lock()
	client.accessToken = ""
	client.lock.Unlock()
	before := store.RefreshToken()
	list, err := client.Conversations(ctx)
	must(err)
	if store.RefreshToken() == before || store.RefreshToken() == "" {
		t.Fatal("the refresh token was not replaced")
	}

	var band *Conversation
	for i := range list {
		if list[i].Kind == KindGroup && list[i].Name == "Band" {
			band = &list[i]
		}
	}
	if band == nil {
		t.Fatalf("no group Band among %+v", list)
	}
	if band.Unread < 2 || band.LastSeq < 2 || band.LastMessageAt.IsZero() {
		t.Fatalf("the group's state is off: %+v", band)
	}
	detail, err := session.Detail(ctx, band.ID)
	must(err)
	if len(detail.Members) != 2 || detail.KeyVersion < 1 || len(detail.Keys) == 0 {
		t.Fatalf("the group's detail is off: %+v", detail)
	}

	// What the other member wrote and shared can be read.
	page, err := client.MessagesAfter(ctx, band.ID, 0)
	must(err)
	var texts []string
	var other string
	var last int64
	for i := range page.Messages {
		message := &page.Messages[i]
		last = message.Seq
		if message.Kind != KindText {
			continue
		}
		content, err := session.Open(ctx, band.ID, message)
		must(err)
		other = message.SenderID
		if content.File == nil {
			texts = append(texts, content.Text)
			continue
		}
		data, err := session.File(ctx, content.File, account.MaxFileBytes)
		must(err)
		if content.File.Name != "notes.txt" || content.File.Type != "text/plain" || string(data) != "file from Mark" || content.Text != "the notes" {
			t.Fatalf("the shared file is off: %+v %q", content.File, data)
		}
		texts = append(texts, "file")
	}
	if len(texts) != 2 || texts[0] != "Hello from Mark" || texts[1] != "file" {
		t.Fatalf("read %q", texts)
	}
	if page.LastSeq != band.LastSeq || last != band.LastSeq {
		t.Fatalf("the last message is %d and %d, the chat says %d", page.LastSeq, last, band.LastSeq)
	}

	// Reading, writing, sharing a file, and deleting.
	must(client.MarkRead(ctx, band.ID, last))
	id := NewID()
	sent, err := session.Send(ctx, band.ID, id, &Content{Text: "Hello from the bridge"})
	must(err)
	if sent.ID != id || sent.Seq != last+1 || sent.SenderID != account.UserID || sent.SentAt.IsZero() {
		t.Fatalf("the sent message is off: %+v", sent)
	}
	file := bytes.Repeat([]byte("bridge "), 1000)
	shared, err := session.SendFile(ctx, band.ID, NewID(), "bridge.bin", "application/octet-stream", file, "from Matrix")
	must(err)
	gone, err := session.Send(ctx, band.ID, NewID(), &Content{Text: "said too soon"})
	must(err)
	must(client.DeleteMessage(ctx, gone.ID))
	page, err = client.MessagesAfter(ctx, band.ID, shared.Seq)
	must(err)
	if len(page.Deleted) != 1 || page.Deleted[0] != gone.ID {
		t.Fatalf("the deleted message is not told: %+v", page)
	}

	// The group can be renamed by its admins only; this member is not one.
	if _, err = client.RenameConversation(ctx, band.ID, "Other"); !Is(err, Refused) {
		t.Fatalf("renaming as a member gave %v", err)
	}

	// Everyone to chat with, a chat of two, and a photo that is not there.
	choices, err := client.Choices(ctx)
	must(err)
	var mark *Person
	for i := range choices.People {
		if choices.People[i].ID == other {
			mark = &choices.People[i]
		}
	}
	if mark == nil || mark.PublicKey == nil || mark.Name == "" {
		t.Fatalf("the other member is not among %+v", choices.People)
	}
	direct, err := session.StartDirect(ctx, mark)
	must(err)
	if direct.Summary.Kind != KindDirect || direct.Summary.OtherUserID == nil || *direct.Summary.OtherUserID != mark.ID {
		t.Fatalf("the chat of two is off: %+v", direct.Summary)
	}
	_, err = session.Send(ctx, direct.Summary.ID, NewID(), &Content{Text: "Just between us"})
	must(err)
	if _, _, err = client.Photo(ctx, mark.ID, 1); !Is(err, Refused) {
		t.Fatalf("a photo that is not there gave %v", err)
	}

	// A bridge reaches the chats only, and takes its own link away.
	if err = client.do(ctx, http.MethodGet, "overview", nil, "", nil); !Is(err, Refused) {
		t.Fatalf("the rest of the member API gave %v", err)
	}
	if os.Getenv("CANTIBEAM_TEST_KEEP") == "" {
		client.Unlink(ctx)
		if _, err = client.Conversations(ctx); !Is(err, Unlinked) {
			t.Fatalf("after unlinking: %v", err)
		}
	}
}
