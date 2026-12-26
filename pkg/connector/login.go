package connector

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"

	"go.mau.fi/util/l10n"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"

	"github.com/dib0/matrix-cantibeam/pkg/cantibeam"
)

const (
	loginFlowID    = "portal"
	stepCode       = "nl.dib0.cantibeam.code"
	stepPassword   = "nl.dib0.cantibeam.chat_password"
	stepComplete   = "nl.dib0.cantibeam.complete"
	fieldCode      = "code"
	fieldPassword  = "chat_password"
	wrongPasswords = 5
)

// GetLoginFlows lists the one way to sign in.
func (c *Connector) GetLoginFlows() []bridgev2.LoginFlow {
	return []bridgev2.LoginFlow{{
		Name:        l10n.Unlocalized("Cantibeam Portal"),
		Description: l10n.Unlocalized("Approve the bridge on the portal in your browser, then enter your chat password."),
		ID:          loginFlowID,
	}}
}

// CreateLogin starts signing a Matrix user in.
func (c *Connector) CreateLogin(_ context.Context, user *bridgev2.User, flowID string) (bridgev2.LoginProcess, error) {
	if flowID != loginFlowID {
		return nil, fmt.Errorf("unknown login flow %q", flowID)
	}
	return &login{main: c, user: user}, nil
}

// login walks a Matrix user through linking: approve on the portal and bring the code back, then open
// the chat keys with the chat password.
type login struct {
	main *Connector
	user *bridgev2.User

	attempt *cantibeam.LinkAttempt
	tokens  *memoryToken
	client  *cantibeam.Client
	account *cantibeam.Account
	tries   int
	done    bool
}

var _ bridgev2.LoginProcessUserInput = (*login)(nil)

// memoryToken holds the refresh token until the link is stored with the Matrix user.
type memoryToken struct{ token string }

func (m *memoryToken) RefreshToken() string { return m.token }

func (m *memoryToken) Save(_ context.Context, token string) error {
	m.token = token
	return nil
}

func (l *login) Start(context.Context) (*bridgev2.LoginStep, error) {
	attempt, err := cantibeam.BeginLink(l.main.Config.PortalURL, l.main.Config.DeviceName)
	if err != nil {
		return nil, err
	}
	l.attempt = attempt
	return &bridgev2.LoginStep{
		Type:   bridgev2.LoginStepTypeUserInput,
		StepID: stepCode,
		Instructions: l10n.Unlocalized("Open this address in your browser, sign in to the portal and approve the bridge. " +
			"The portal then shows a code: send it here.\n\n" + attempt.Authorize),
		UserInputParams: &bridgev2.LoginUserInputParams{Fields: []bridgev2.LoginInputDataField{{
			Type: bridgev2.LoginInputFieldTypeToken,
			ID:   fieldCode,
			Name: l10n.Unlocalized("Code from the portal"),
		}}},
	}, nil
}

func (l *login) SubmitUserInput(ctx context.Context, input map[string]string) (*bridgev2.LoginStep, error) {
	if l.client == nil {
		return l.submitCode(ctx, input[fieldCode])
	}
	return l.submitPassword(ctx, input[fieldPassword])
}

func (l *login) submitCode(ctx context.Context, code string) (*bridgev2.LoginStep, error) {
	tokens, err := l.attempt.Complete(ctx, l.main.http, code)
	if err != nil {
		return nil, err
	}
	l.tokens = &memoryToken{}
	client, err := cantibeam.NewClient(l.main.Config.PortalURL, l.main.http, l.tokens)
	if err != nil {
		return nil, err
	}
	if err = client.Accept(ctx, tokens); err != nil {
		return nil, err
	}
	l.client = client
	if l.account, err = client.Account(ctx); err != nil {
		l.Cancel()
		return nil, err
	}
	if l.account.Identity == nil {
		l.Cancel()
		return nil, errors.New("you have no chat password yet. Open Chat on the portal or in the Cantibeam app, choose a chat password there, and sign in to the bridge again")
	}
	return l.passwordStep("Linked as " + l.account.Name + ". Now send your chat password: it opens your chat keys, so the bridge can read and write your messages. " +
		"The bridge keeps the opened keys, not the password."), nil
}

func (l *login) passwordStep(instructions string) *bridgev2.LoginStep {
	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeUserInput,
		StepID:       stepPassword,
		Instructions: l10n.Unlocalized(instructions),
		UserInputParams: &bridgev2.LoginUserInputParams{Fields: []bridgev2.LoginInputDataField{{
			Type: bridgev2.LoginInputFieldTypePassword,
			ID:   fieldPassword,
			Name: l10n.Unlocalized("Chat password"),
		}}},
	}
}

func (l *login) submitPassword(ctx context.Context, password string) (*bridgev2.LoginStep, error) {
	privateKey, err := cantibeam.Unlock(l.account.Identity, password)
	if errors.Is(err, cantibeam.ErrWrongKey) {
		l.tries++
		if l.tries >= wrongPasswords {
			l.Cancel()
			return nil, errors.New("that is not your chat password. Sign in again when you have it")
		}
		return l.passwordStep("That is not your chat password. Try again."), nil
	} else if err != nil {
		l.Cancel()
		return nil, err
	}
	meta := &UserLoginMetadata{
		Portal:       l.client.Portal(),
		RefreshToken: l.tokens.token,
		PublicKey:    l.account.Identity.PublicKey,
		PrivateKey:   base64.StdEncoding.EncodeToString(privateKey),
	}
	userLogin, err := l.user.NewLogin(ctx, &database.UserLogin{
		ID:         networkid.UserLoginID(l.account.UserID),
		RemoteName: l.account.Name,
		Metadata:   meta,
	}, &bridgev2.NewLoginParams{DeleteOnConflict: true})
	if err != nil {
		l.Cancel()
		return nil, fmt.Errorf("the link could not be stored: %w", err)
	}
	l.done = true
	// The link's own client took the token over; this one must not use it again.
	l.tokens.token = ""
	go userLogin.Client.Connect(userLogin.Log.WithContext(l.main.br.BackgroundCtx))
	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeComplete,
		StepID:       stepComplete,
		Instructions: l10n.Unlocalized("Signed in as " + l.account.Name + ". Your chats come in as rooms now."),
		CompleteParams: &bridgev2.LoginCompleteParams{
			UserLoginID: userLogin.ID,
			UserLogin:   userLogin,
		},
	}, nil
}

// Cancel takes a link away that was made on the portal but never finished here.
func (l *login) Cancel() {
	if l.client != nil && !l.done && l.tokens.token != "" {
		ctx, cancel := context.WithTimeout(l.main.br.BackgroundCtx, unlinkTimeout)
		defer cancel()
		l.client.Unlink(ctx)
	}
}
