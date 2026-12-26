// Package cantibeam talks to a Cantibeam Portal as one of its members: the chat API and the encryption
// that goes with it.
//
// The encryption follows the portal's own clients (ChatCrypto.cs in the mobile app, crypto.js in the
// browser). The three must stay in step; the test vectors in testdata are the ones those clients are
// checked against.
//
//   - Every member has an ECDH P-256 key pair. The private key (PKCS #8) is encrypted with AES-256-GCM
//     under a key made from the chat password with PBKDF2-HMAC-SHA256; only that form is on the portal.
//   - Every chat has an AES-256 key per version. For each member it is encrypted with a key agreed
//     between a one-time key pair and the member's public key (ECDH, then HKDF-SHA256).
//   - Messages and files are encrypted with AES-256-GCM; a message is bound to its chat, key version
//     and sender.
package cantibeam

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/hkdf"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/text/unicode/norm"
)

const (
	ivBytes    = 12
	tagBytes   = 16
	pointBytes = 65
	keyBytes   = 32
	keyInfo    = "cantibeam-chat-key-v1"
)

// ErrWrongKey means something could not be opened with the key at hand: the wrong chat password, a chat
// key made for someone else, or content that was changed on the way.
var ErrWrongKey = errors.New("cantibeam: this does not open with the key at hand")

// Content is what a member wrote: text, and optionally a shared file.
type Content struct {
	Text string      `json:"t"`
	File *Attachment `json:"f,omitempty"`
}

// Attachment describes a shared file inside its message: where it is, what it was called, and the key
// that opens it.
type Attachment struct {
	ID   string `json:"id"`
	Name string `json:"n"`
	Type string `json:"m"`
	Size int64  `json:"s"`
	Key  string `json:"k"`
	IV   string `json:"i"`
}

// Unlock opens the member's private key (PKCS #8) with the chat password.
func Unlock(identity *Identity, password string) ([]byte, error) {
	salt, err := base64.StdEncoding.DecodeString(identity.Salt)
	if err != nil {
		return nil, fmt.Errorf("cantibeam: unreadable salt: %w", err)
	}
	wrapped, err := base64.StdEncoding.DecodeString(identity.WrappedPrivateKey)
	if err != nil {
		return nil, fmt.Errorf("cantibeam: unreadable private key: %w", err)
	}
	if identity.Iterations < 1 {
		return nil, errors.New("cantibeam: unreadable number of rounds")
	}
	// The password is normalised the way the portal's clients do (NFKC), so that the same password typed
	// on another keyboard gives the same key.
	key, err := pbkdf2.Key(sha256.New, norm.NFKC.String(password), salt, identity.Iterations, keyBytes)
	if err != nil {
		return nil, err
	}
	privateKey, err := open(key, wrapped, nil)
	if err != nil {
		return nil, err
	}
	if _, err = parsePrivate(privateKey); err != nil {
		return nil, err
	}
	return privateKey, nil
}

// PublicKeyOf gives the public key that belongs to a private key, in the portal's form (the
// uncompressed point, base64).
func PublicKeyOf(privateKey []byte) (string, error) {
	key, err := parsePrivate(privateKey)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(key.PublicKey().Bytes()), nil
}

// NewConversationKey makes a new key for a chat.
func NewConversationKey() []byte {
	key := make([]byte, keyBytes)
	_, _ = rand.Read(key)
	return key
}

// WrapKey encrypts a chat's key for the member with recipientPublicKey.
func WrapKey(conversationKey []byte, recipientPublicKey, conversationID string, version int) (string, error) {
	if len(conversationKey) != keyBytes {
		return "", errors.New("cantibeam: a chat key is 32 bytes")
	}
	recipientPoint, err := base64.StdEncoding.DecodeString(recipientPublicKey)
	if err != nil {
		return "", fmt.Errorf("cantibeam: unreadable public key: %w", err)
	}
	recipient, err := ecdh.P256().NewPublicKey(recipientPoint)
	if err != nil || len(recipientPoint) != pointBytes {
		return "", errors.New("cantibeam: not a public key")
	}
	oneTime, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return "", err
	}
	point := oneTime.PublicKey().Bytes()
	secret, err := oneTime.ECDH(recipient)
	if err != nil {
		return "", err
	}
	kek, err := hkdf.Key(sha256.New, secret, concat(point, recipientPoint), keyInfo, keyBytes)
	if err != nil {
		return "", err
	}
	sealed, err := seal(kek, conversationKey, keyBinding(conversationID, version))
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(concat(point, sealed)), nil
}

// UnwrapKey opens a chat's key from its envelope. It fails with ErrWrongKey when the envelope was not
// made for this private key, chat and version.
func UnwrapKey(envelope string, privateKey []byte, conversationID string, version int) ([]byte, error) {
	data, err := base64.StdEncoding.DecodeString(envelope)
	if err != nil || len(data) <= pointBytes {
		return nil, ErrWrongKey
	}
	mine, err := parsePrivate(privateKey)
	if err != nil {
		return nil, err
	}
	oneTime, err := ecdh.P256().NewPublicKey(data[:pointBytes])
	if err != nil {
		return nil, ErrWrongKey
	}
	secret, err := mine.ECDH(oneTime)
	if err != nil {
		return nil, ErrWrongKey
	}
	kek, err := hkdf.Key(sha256.New, secret, concat(data[:pointBytes], mine.PublicKey().Bytes()), keyInfo, keyBytes)
	if err != nil {
		return nil, err
	}
	return open(kek, data[pointBytes:], keyBinding(conversationID, version))
}

// Encrypt makes the body of a message from what a member wrote.
func Encrypt(conversationKey []byte, conversationID string, version int, senderID string, content *Content) (string, error) {
	plain, err := json.Marshal(content)
	if err != nil {
		return "", err
	}
	sealed, err := seal(conversationKey, plain, messageBinding(conversationID, version, senderID))
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(sealed), nil
}

// Decrypt reads what a message says. It fails with ErrWrongKey when the message does not open with this
// key (or was changed on the way).
func Decrypt(conversationKey []byte, conversationID string, message *Message) (*Content, error) {
	if message.SenderID == "" || message.Body == "" {
		return nil, ErrWrongKey
	}
	sealed, err := base64.StdEncoding.DecodeString(message.Body)
	if err != nil {
		return nil, ErrWrongKey
	}
	plain, err := open(conversationKey, sealed, messageBinding(conversationID, message.KeyVersion, message.SenderID))
	if err != nil {
		return nil, err
	}
	var content Content
	if err = json.Unmarshal(plain, &content); err != nil {
		return nil, ErrWrongKey
	}
	return &content, nil
}

// EncryptFile encrypts a file with a key of its own. The key and IV go into the message; the cipher text
// is what the portal stores.
func EncryptFile(data []byte) (cipherText []byte, key, iv string, err error) {
	fileKey := make([]byte, keyBytes)
	_, _ = rand.Read(fileKey)
	sealed, err := seal(fileKey, data, nil)
	if err != nil {
		return nil, "", "", err
	}
	return sealed[ivBytes:], base64.StdEncoding.EncodeToString(fileKey), base64.StdEncoding.EncodeToString(sealed[:ivBytes]), nil
}

// DecryptFile opens a shared file with the key and IV from its message.
func DecryptFile(cipherText []byte, key, iv string) ([]byte, error) {
	fileKey, err := base64.StdEncoding.DecodeString(key)
	if err != nil {
		return nil, ErrWrongKey
	}
	nonce, err := base64.StdEncoding.DecodeString(iv)
	if err != nil || len(nonce) != ivBytes {
		return nil, ErrWrongKey
	}
	return open(fileKey, concat(nonce, cipherText), nil)
}

// SecurityCode gives the thirty digits of a public key that two members can compare to be sure nobody
// put another key in between.
func SecurityCode(publicKey string) (string, error) {
	point, err := base64.StdEncoding.DecodeString(publicKey)
	if err != nil {
		return "", fmt.Errorf("cantibeam: unreadable public key: %w", err)
	}
	hash := sha256.Sum256(point)
	groups := make([]string, 6)
	for i := range groups {
		var value uint64
		for b := 0; b < 5; b++ {
			value = value<<8 | uint64(hash[i*5+b])
		}
		groups[i] = fmt.Sprintf("%05d", value%100000)
	}
	return strings.Join(groups, " "), nil
}

func parsePrivate(privateKey []byte) (*ecdh.PrivateKey, error) {
	parsed, err := x509.ParsePKCS8PrivateKey(privateKey)
	if err != nil {
		return nil, fmt.Errorf("cantibeam: unreadable private key: %w", err)
	}
	switch key := parsed.(type) {
	case *ecdsa.PrivateKey:
		return key.ECDH()
	case *ecdh.PrivateKey:
		return key, nil
	default:
		return nil, errors.New("cantibeam: the private key is not a P-256 key")
	}
}

func keyBinding(conversationID string, version int) []byte {
	return fmt.Appendf(nil, "%s:%d", strings.ToLower(conversationID), version)
}

func messageBinding(conversationID string, version int, senderID string) []byte {
	return fmt.Appendf(nil, "%s:%d:%s", strings.ToLower(conversationID), version, strings.ToLower(senderID))
}

// seal encrypts with AES-256-GCM and gives IV, cipher text and tag in one piece.
func seal(key, plain, binding []byte) ([]byte, error) {
	gcm, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	iv := make([]byte, ivBytes, ivBytes+len(plain)+tagBytes)
	_, _ = rand.Read(iv)
	return gcm.Seal(iv, iv, plain, binding), nil
}

func open(key, sealed, binding []byte) ([]byte, error) {
	if len(sealed) < ivBytes+tagBytes {
		return nil, ErrWrongKey
	}
	gcm, err := newGCM(key)
	if err != nil {
		return nil, ErrWrongKey
	}
	plain, err := gcm.Open(nil, sealed[:ivBytes], sealed[ivBytes:], binding)
	if err != nil {
		return nil, ErrWrongKey
	}
	return plain, nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	if len(key) != keyBytes {
		return nil, errors.New("cantibeam: a key is 32 bytes")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func concat(a, b []byte) []byte {
	out := make([]byte, 0, len(a)+len(b))
	return append(append(out, a...), b...)
}
