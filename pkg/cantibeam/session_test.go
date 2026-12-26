package cantibeam

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
)

var ctx = context.Background()

func mustSend(t *testing.T, s *Session, chat, text string) *Message {
	t.Helper()
	sent, err := s.Send(ctx, chat, NewID(), &Content{Text: text})
	if err != nil {
		t.Fatalf("send %q: %v", text, err)
	}
	return sent
}

// texts reads every message a member wrote in the chat, as the session can open them.
func texts(t *testing.T, s *Session, chat string) []string {
	t.Helper()
	page, err := s.Client.MessagesAfter(ctx, chat, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for i := range page.Messages {
		if page.Messages[i].Kind != KindText {
			continue
		}
		content, err := s.Open(ctx, chat, &page.Messages[i])
		switch {
		case errors.Is(err, ErrNoKey):
			out = append(out, "(no key)")
		case err != nil:
			t.Fatalf("open: %v", err)
		default:
			out = append(out, content.Text)
		}
	}
	return out
}

func TestMembersReadWhatTheOtherWrote(t *testing.T) {
	portal := newFakePortal(t)
	anna, ben := portal.member("Anna"), portal.member("Ben")
	chat := portal.group("Band", anna, ben)

	mustSend(t, anna, chat, "Zondag om 9:30")
	mustSend(t, ben, chat, "Ik ben er")

	for _, s := range []*Session{anna, ben} {
		if got := strings.Join(texts(t, s, chat), "|"); got != "Zondag om 9:30|Ik ben er" {
			t.Errorf("read %q", got)
		}
	}
}

func TestAMessageSentTwiceArrivesOnce(t *testing.T) {
	portal := newFakePortal(t)
	anna := portal.member("Anna")
	chat := portal.group("Band", anna)
	id := NewID()
	first, err := anna.Send(ctx, chat, id, &Content{Text: "een"})
	if err != nil {
		t.Fatal(err)
	}
	again, err := anna.Send(ctx, chat, id, &Content{Text: "een"})
	if err != nil || again.Seq != first.Seq {
		t.Fatalf("again = %+v (%v), want seq %d", again, err, first.Seq)
	}
}

func TestANewKeyIsMadeAfterSomeoneLeft(t *testing.T) {
	portal := newFakePortal(t)
	anna, ben, cees := portal.member("Anna"), portal.member("Ben"), portal.member("Cees")
	chat := portal.group("Band", anna, ben, cees)
	mustSend(t, cees, chat, "tot ziens")

	if err := anna.Client.RemoveMember(ctx, chat, cees.Me); err != nil {
		t.Fatal(err)
	}
	// Ben read the chat before Cees left, so he finds out when he writes.
	if _, err := ben.Detail(ctx, chat); err != nil {
		t.Fatal(err)
	}
	sent := mustSend(t, ben, chat, "nu met zijn tweeën")
	if sent.KeyVersion != 2 {
		t.Errorf("key version = %d, want 2", sent.KeyVersion)
	}
	if got := strings.Join(texts(t, anna, chat), "|"); got != "tot ziens|nu met zijn tweeën" {
		t.Errorf("Anna read %q", got)
	}
	// Whoever left has no key for what follows.
	portal.lock.Lock()
	_, ceesHasNewKey := portal.chats[chat].keys[2][cees.Me]
	portal.lock.Unlock()
	if ceesHasNewKey {
		t.Error("the member who left got the new key")
	}
}

func TestAStaleKeyIsNoticedWhenSending(t *testing.T) {
	portal := newFakePortal(t)
	anna, ben, cees := portal.member("Anna"), portal.member("Ben"), portal.member("Cees")
	chat := portal.group("Band", anna, ben, cees)
	mustSend(t, ben, chat, "een") // Ben now knows the chat with key 1.

	if err := anna.Client.RemoveMember(ctx, chat, cees.Me); err != nil {
		t.Fatal(err)
	}
	mustSend(t, anna, chat, "twee") // Anna makes key 2.

	if sent := mustSend(t, ben, chat, "drie"); sent.KeyVersion != 2 {
		t.Errorf("key version = %d, want 2", sent.KeyVersion)
	}
	if got := strings.Join(texts(t, anna, chat), "|"); got != "een|twee|drie" {
		t.Errorf("Anna read %q", got)
	}
}

func TestAMemberWithoutTheKeyGetsItFromAnother(t *testing.T) {
	portal := newFakePortal(t)
	anna, ben := portal.member("Anna"), portal.member("Ben")
	chat := portal.group("Band", anna, ben)
	mustSend(t, anna, chat, "welkom")

	// Ben set a new chat password: his key for this chat is gone.
	portal.lock.Lock()
	delete(portal.chats[chat].keys[1], ben.Me)
	portal.lock.Unlock()
	ben = NewSession(ben.Client, ben.Me, ben.privateKey)

	if got := strings.Join(texts(t, ben, chat), "|"); got != "(no key)" {
		t.Fatalf("before: Ben read %q", got)
	}
	if _, err := ben.Send(ctx, chat, NewID(), &Content{Text: "hallo?"}); !errors.Is(err, ErrNoKey) {
		t.Fatalf("send without key: %v, want ErrNoKey", err)
	}
	list, err := anna.Client.Conversations(ctx)
	if err != nil || len(list) != 1 || !list[0].WaitingForKeys {
		t.Fatalf("list = %+v (%v), want one chat that waits for keys", list, err)
	}
	if err = anna.ShareKeys(ctx, chat); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(texts(t, ben, chat), "|"); got != "welkom" {
		t.Errorf("after: Ben read %q", got)
	}
}

func TestAFileIsSharedEncrypted(t *testing.T) {
	portal := newFakePortal(t)
	anna, ben := portal.member("Anna"), portal.member("Ben")
	chat := portal.group("Band", anna, ben)
	data := bytes.Repeat([]byte("Amazing grace "), 100)

	sent, err := anna.SendFile(ctx, chat, NewID(), "grace.txt", "text/plain", data, "voor zondag")
	if err != nil {
		t.Fatal(err)
	}
	content, err := ben.Open(ctx, chat, sent)
	if err != nil || content.Text != "voor zondag" || content.File == nil || content.File.Name != "grace.txt" || content.File.Size != int64(len(data)) {
		t.Fatalf("content = %+v (%v)", content, err)
	}
	portal.lock.Lock()
	stored := portal.files[content.File.ID]
	portal.lock.Unlock()
	if bytes.Contains(stored, []byte("Amazing")) {
		t.Error("the portal can read the file")
	}
	got, err := ben.File(ctx, content.File, int64(len(data)))
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("file = %d bytes (%v), want %d", len(got), err, len(data))
	}
	if _, err = ben.File(ctx, content.File, 10); !Is(err, Refused) {
		t.Errorf("a file over the limit: %v, want refused", err)
	}
}

func TestADirectChatIsStartedOnce(t *testing.T) {
	portal := newFakePortal(t)
	anna, ben := portal.member("Anna"), portal.member("Ben")
	choices, err := anna.Client.Choices(ctx)
	if err != nil || len(choices.People) != 1 {
		t.Fatalf("choices = %+v (%v)", choices, err)
	}
	first, err := anna.StartDirect(ctx, &choices.People[0])
	if err != nil {
		t.Fatal(err)
	}
	mustSend(t, anna, first.Summary.ID, "hoi Ben")
	if got := strings.Join(texts(t, ben, first.Summary.ID), "|"); got != "hoi Ben" {
		t.Errorf("Ben read %q", got)
	}
	again, err := anna.StartDirect(ctx, &choices.People[0])
	if err != nil || again.Summary.ID != first.Summary.ID {
		t.Fatalf("again = %s (%v), want %s", again.Summary.ID, err, first.Summary.ID)
	}
	// The chat that was there keeps its own key.
	mustSend(t, anna, first.Summary.ID, "nog een")
	if got := strings.Join(texts(t, ben, first.Summary.ID), "|"); got != "hoi Ben|nog een" {
		t.Errorf("Ben read %q", got)
	}
}

func TestTheClientGetsANewTokenWhenItsOwnRanOut(t *testing.T) {
	portal := newFakePortal(t)
	anna := portal.member("Anna")
	tokens := anna.Client.tokens.(*memoryTokens)
	if _, err := anna.Client.Account(ctx); err != nil {
		t.Fatal(err)
	}
	first := tokens.RefreshToken()
	portal.expire()
	account, err := anna.Client.Account(ctx)
	if err != nil || account.Name != "Anna" {
		t.Fatalf("account = %+v (%v)", account, err)
	}
	if tokens.RefreshToken() == first || tokens.saves != 2 {
		t.Errorf("the new refresh token was not kept (saves: %d)", tokens.saves)
	}
}

func TestARemovedLinkIsForgotten(t *testing.T) {
	portal := newFakePortal(t)
	anna := portal.member("Anna")
	if _, err := anna.Client.Account(ctx); err != nil {
		t.Fatal(err)
	}
	portal.lock.Lock()
	portal.access, portal.refresh = map[string]string{}, map[string]string{}
	portal.lock.Unlock()

	if _, err := anna.Client.Account(ctx); !Is(err, Unlinked) {
		t.Fatalf("err = %v, want unlinked", err)
	}
	if anna.Client.tokens.RefreshToken() != "" {
		t.Error("the refused token was kept")
	}
}

func TestLinkingExchangesTheCodeFromThePortal(t *testing.T) {
	portal := newFakePortal(t)
	anna := portal.member("Anna")
	attempt, err := BeginLink(portal.server.URL, "Matrix bridge")
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{"/oauth/authorize?", "client_id=cantibeam-bridge", "code_challenge_method=S256", "response_type=code", "device_name=Matrix+bridge"} {
		if !strings.Contains(attempt.Authorize, part) {
			t.Errorf("%s lacks %s", attempt.Authorize, part)
		}
	}
	if _, err = attempt.Complete(ctx, portal.server.Client(), "wrong"); !Is(err, Refused) {
		t.Errorf("a wrong code: %v, want refused", err)
	}
	tokens, err := attempt.Complete(ctx, portal.server.Client(), " "+portal.code(anna.Me)+"\n")
	if err != nil {
		t.Fatal(err)
	}
	store := &memoryTokens{}
	client, _ := NewClient(portal.server.URL, portal.server.Client(), store)
	if err = client.Accept(ctx, tokens); err != nil {
		t.Fatal(err)
	}
	account, err := client.Account(ctx)
	if err != nil || account.UserID != anna.Me {
		t.Fatalf("account = %+v (%v)", account, err)
	}
	client.Unlink(ctx)
	if store.RefreshToken() != "" {
		t.Error("the token was kept after unlinking")
	}
}

func TestAPortalAddressIsReadAsTyped(t *testing.T) {
	for typed, want := range map[string]string{
		"portal.example.org":             "https://portal.example.org/",
		" https://portal.example.org/x ": "https://portal.example.org/x/",
		"http://192.168.1.5:5080/":       "http://192.168.1.5:5080/",
	} {
		if got, err := ParsePortal(typed); err != nil || got.String() != want {
			t.Errorf("%q = %v (%v), want %s", typed, got, err, want)
		}
	}
	for _, typed := range []string{"", "ftp://portal.example.org", "https://portal.example.org/?a=b", "https://me:pw@portal.example.org"} {
		if _, err := ParsePortal(typed); err == nil {
			t.Errorf("%q was accepted", typed)
		}
	}
}

func TestARefusalCarriesThePortalsReason(t *testing.T) {
	portal := newFakePortal(t)
	anna, ben := portal.member("Anna"), portal.member("Ben")
	chat := portal.group("Band", anna, ben)
	err := ben.Client.RemoveMember(ctx, chat, anna.Me) // Ben is no admin.
	if !Is(err, Refused) || err.Error() != "You may not do this." {
		t.Errorf("err = %v", err)
	}
}
