package cantibeam

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/url"
	"strings"
)

// LinkAttempt is one attempt to link a bridge to a portal: the address to open in a browser, and what is
// needed to use the answer.
type LinkAttempt struct {
	portal *url.URL
	// Authorize is the portal's consent page for this attempt.
	Authorize string
	// The PKCE verifier; it never leaves the bridge until the code is exchanged, so a code that someone
	// else sees is of no use to them.
	verifier string
}

// BeginLink starts an attempt to link a bridge that shows on the portal as deviceName. The member opens
// Authorize, signs in, approves, and gets a code to bring back (OAuth 2.0 with PKCE; the portal shows the
// code on its own page, because a bridge has no address a browser could be sent to).
func BeginLink(portal, deviceName string) (*LinkAttempt, error) {
	parsed, err := ParsePortal(portal)
	if err != nil {
		return nil, err
	}
	raw := make([]byte, 32)
	_, _ = rand.Read(raw)
	verifier := base64.RawURLEncoding.EncodeToString(raw)
	challenge := sha256.Sum256([]byte(verifier))
	deviceName = strings.TrimSpace(deviceName)
	if deviceName == "" {
		deviceName = "Matrix bridge"
	}
	if len(deviceName) > 100 {
		deviceName = deviceName[:100]
	}
	query := url.Values{
		"client_id":             {ClientID},
		"redirect_uri":          {RedirectURI},
		"response_type":         {"code"},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(challenge[:])},
		"code_challenge_method": {"S256"},
		"device_name":           {deviceName},
	}
	return &LinkAttempt{portal: parsed, Authorize: parsed.String() + "oauth/authorize?" + query.Encode(), verifier: verifier}, nil
}

// Complete exchanges the code the member brought back for the tokens of the new link.
func (a *LinkAttempt) Complete(ctx context.Context, httpClient *http.Client, code string) (*Tokens, error) {
	code = strings.TrimSpace(code)
	if code == "" {
		return nil, &Error{Failure: Refused, Message: "Enter the code the portal showed."}
	}
	tokens, _, err := postToken(ctx, httpClient, a.portal, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"code_verifier": {a.verifier},
		"redirect_uri":  {RedirectURI},
		"client_id":     {ClientID},
	})
	if Is(err, Refused) {
		return nil, &Error{Failure: Refused, Message: "The portal did not accept this code. Codes work once and for a short time: start again.", Cause: err}
	}
	return tokens, err
}
