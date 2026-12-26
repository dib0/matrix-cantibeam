// Package connector bridges the chat of a Cantibeam Portal to Matrix, on the mautrix bridge framework.
//
// Every Matrix user who signs in gets a link to the portal of their own, like one more device of theirs:
// the bridge reads and writes as that member, with that member's chat keys.
package connector

import (
	"context"
	"net/http"
	"time"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
)

// Connector is the bridge's side of the framework: what the network is called, how to sign in, and what
// belongs to one signed-in member.
type Connector struct {
	br     *bridgev2.Bridge
	Config Config
	http   *http.Client
}

var (
	_ bridgev2.NetworkConnector        = (*Connector)(nil)
	_ bridgev2.ConfigValidatingNetwork = (*Connector)(nil)
)

// Init keeps the bridge for later.
func (c *Connector) Init(bridge *bridgev2.Bridge) {
	c.br = bridge
	// Long enough for a shared file over a slow line; every call also ends with its context.
	c.http = &http.Client{Timeout: 5 * time.Minute}
}

// Start has nothing to do: every member's link starts on its own.
func (c *Connector) Start(context.Context) error { return nil }

// GetName says what the network is called.
func (c *Connector) GetName() bridgev2.BridgeName {
	return bridgev2.BridgeName{
		DisplayName:          "Cantibeam",
		NetworkURL:           "https://cantibeam.com",
		NetworkID:            "cantibeam",
		BeeperBridgeType:     "github.com/dib0/matrix-cantibeam",
		DefaultPort:          29345,
		DefaultCommandPrefix: "!cb",
	}
}

// GetCapabilities says what the network can do as a whole.
func (c *Connector) GetCapabilities() *bridgev2.NetworkGeneralCapabilities {
	return &bridgev2.NetworkGeneralCapabilities{
		Provisioning: bridgev2.ProvisioningCapabilities{
			ResolveIdentifier: bridgev2.ResolveIdentifierCapabilities{
				CreateDM:       true,
				LookupUsername: true,
				ContactList:    true,
				Search:         true,
			},
		},
	}
}

// GetBridgeInfoVersion numbers what rooms are told about the bridge; raise one to tell them again.
func (c *Connector) GetBridgeInfoVersion() (info, capabilities int) { return 1, 1 }

// GetDBMetaTypes names what the bridge keeps of its own with a link, a room and a message.
func (c *Connector) GetDBMetaTypes() database.MetaTypes {
	return database.MetaTypes{
		Portal:    func() any { return &PortalMetadata{} },
		Message:   func() any { return &MessageMetadata{} },
		UserLogin: func() any { return &UserLoginMetadata{} },
	}
}

// UserLoginMetadata is what the bridge keeps of a member's link.
type UserLoginMetadata struct {
	// Portal is the portal the member is linked to.
	Portal string `json:"portal"`
	// RefreshToken gets new access tokens; the portal replaces it at every use.
	RefreshToken string `json:"refresh_token"`
	// PublicKey and PrivateKey (PKCS #8, base64) are the member's chat keys, opened with the chat
	// password when signing in. The password itself is not kept.
	PublicKey  string `json:"public_key"`
	PrivateKey string `json:"private_key"`
}

// PortalMetadata is what the bridge keeps of a chat's room.
type PortalMetadata struct {
	// LastSeq is the number of the last message that went to Matrix.
	LastSeq int64 `json:"last_seq"`
	// Started is true once the room's first messages were chosen.
	Started bool `json:"started"`
}

// MessageMetadata is what the bridge keeps of a message.
type MessageMetadata struct {
	// Seq is the message's number in its chat.
	Seq int64 `json:"seq"`
}
