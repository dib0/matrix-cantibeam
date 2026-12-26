package cantibeam

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"testing"
)

// One set of values as one of the portal's own clients made it (see testdata/chat-vectors.json, which is
// tests/remote-pages/chat-vectors.json of Cantibeam).
type vector struct {
	Password        string   `json:"password"`
	Identity        Identity `json:"identity"`
	PrivateKey      string   `json:"privateKey"`
	SecurityCode    string   `json:"securityCode"`
	ConversationID  string   `json:"conversationId"`
	SenderID        string   `json:"senderId"`
	Version         int      `json:"version"`
	ConversationKey string   `json:"conversationKey"`
	Envelope        string   `json:"envelope"`
	Text            string   `json:"text"`
	Body            string   `json:"body"`
	FileCipher      string   `json:"fileCipher"`
	FilePlain       string   `json:"filePlain"`
}

func vectors(t *testing.T) map[string]vector {
	t.Helper()
	data, err := os.ReadFile("testdata/chat-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var all map[string]vector
	if err = json.Unmarshal(data, &all); err != nil {
		t.Fatal(err)
	}
	return all
}

func TestReadsWhatThePortalsClientsEncrypted(t *testing.T) {
	for maker, v := range vectors(t) {
		t.Run(maker, func(t *testing.T) {
			privateKey, err := Unlock(&v.Identity, v.Password)
			if err != nil {
				t.Fatalf("unlock: %v", err)
			}
			if got := base64.StdEncoding.EncodeToString(privateKey); got != v.PrivateKey {
				t.Errorf("private key = %s, want %s", got, v.PrivateKey)
			}
			if public, err := PublicKeyOf(privateKey); err != nil || public != v.Identity.PublicKey {
				t.Errorf("public key = %s (%v), want %s", public, err, v.Identity.PublicKey)
			}
			if code, err := SecurityCode(v.Identity.PublicKey); err != nil || code != v.SecurityCode {
				t.Errorf("security code = %s (%v), want %s", code, err, v.SecurityCode)
			}

			key, err := UnwrapKey(v.Envelope, privateKey, v.ConversationID, v.Version)
			if err != nil {
				t.Fatalf("unwrap: %v", err)
			}
			if got := base64.StdEncoding.EncodeToString(key); got != v.ConversationKey {
				t.Errorf("chat key = %s, want %s", got, v.ConversationKey)
			}

			content, err := Decrypt(key, v.ConversationID, &Message{SenderID: v.SenderID, KeyVersion: v.Version, Body: v.Body})
			if err != nil {
				t.Fatalf("decrypt: %v", err)
			}
			if content.Text != v.Text {
				t.Errorf("text = %q, want %q", content.Text, v.Text)
			}
			if content.File == nil || content.File.Name != "grace.txt" || content.File.Type != "text/plain" {
				t.Fatalf("file = %+v", content.File)
			}
			cipherText, _ := base64.StdEncoding.DecodeString(v.FileCipher)
			plain, err := DecryptFile(cipherText, content.File.Key, content.File.IV)
			if err != nil {
				t.Fatalf("file: %v", err)
			}
			if got := base64.StdEncoding.EncodeToString(plain); got != v.FilePlain {
				t.Errorf("file = %s, want %s", got, v.FilePlain)
			}
		})
	}
}

func TestAWrongPasswordDoesNotOpenTheKeys(t *testing.T) {
	v := vectors(t)["dotnet"]
	if _, err := Unlock(&v.Identity, v.Password+"x"); !errors.Is(err, ErrWrongKey) {
		t.Errorf("err = %v, want ErrWrongKey", err)
	}
}

func TestWhatIsEncryptedHereOpensAgain(t *testing.T) {
	v := vectors(t)["dotnet"]
	privateKey, _ := base64.StdEncoding.DecodeString(v.PrivateKey)
	chatID, sender := NewID(), NewID()
	key := NewConversationKey()

	envelope, err := WrapKey(key, v.Identity.PublicKey, chatID, 2)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := UnwrapKey(envelope, privateKey, chatID, 2); err != nil || !bytes.Equal(got, key) {
		t.Fatalf("unwrap = %x (%v), want %x", got, err, key)
	}
	// A key is bound to its chat and version.
	if _, err = UnwrapKey(envelope, privateKey, chatID, 3); !errors.Is(err, ErrWrongKey) {
		t.Errorf("other version: err = %v, want ErrWrongKey", err)
	}
	if _, err = UnwrapKey(envelope, privateKey, NewID(), 2); !errors.Is(err, ErrWrongKey) {
		t.Errorf("other chat: err = %v, want ErrWrongKey", err)
	}

	body, err := Encrypt(key, chatID, 2, sender, &Content{Text: "Zondag om 9:30"})
	if err != nil {
		t.Fatal(err)
	}
	content, err := Decrypt(key, chatID, &Message{SenderID: sender, KeyVersion: 2, Body: body})
	if err != nil || content.Text != "Zondag om 9:30" || content.File != nil {
		t.Fatalf("content = %+v (%v)", content, err)
	}
	// A message is bound to its sender: nobody can pass it off as someone else's.
	if _, err = Decrypt(key, chatID, &Message{SenderID: NewID(), KeyVersion: 2, Body: body}); !errors.Is(err, ErrWrongKey) {
		t.Errorf("other sender: err = %v, want ErrWrongKey", err)
	}

	data := []byte("Amazing grace, how sweet the sound")
	cipherText, fileKey, iv, err := EncryptFile(data)
	if err != nil {
		t.Fatal(err)
	}
	if plain, err := DecryptFile(cipherText, fileKey, iv); err != nil || !bytes.Equal(plain, data) {
		t.Fatalf("file = %q (%v)", plain, err)
	}
	cipherText[0] ^= 1
	if _, err = DecryptFile(cipherText, fileKey, iv); !errors.Is(err, ErrWrongKey) {
		t.Errorf("changed file: err = %v, want ErrWrongKey", err)
	}
}

func TestNewIDsAreGUIDs(t *testing.T) {
	id := NewID()
	if len(id) != 36 || id[8] != '-' || id[13] != '-' || id[14] != '4' || id[18] != '-' || id[23] != '-' {
		t.Errorf("id = %q", id)
	}
	if id == NewID() {
		t.Error("two ids are the same")
	}
}
