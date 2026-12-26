package connector

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"

	"github.com/dib0/matrix-cantibeam/pkg/cantibeam"
)

var (
	_ bridgev2.IdentifierResolvingNetworkAPI = (*Client)(nil)
	_ bridgev2.ContactListingNetworkAPI      = (*Client)(nil)
	_ bridgev2.UserSearchingNetworkAPI       = (*Client)(nil)
)

// ResolveIdentifier finds a member of the organisation by name (or id) and, when asked, starts the chat
// with them. Two members only ever have one chat together: an existing one is given back.
func (c *Client) ResolveIdentifier(ctx context.Context, identifier string, createChat bool) (*bridgev2.ResolveIdentifierResponse, error) {
	if c.session == nil {
		return nil, bridgev2.ErrNotLoggedIn
	}
	people, err := c.allPeople(ctx, true)
	if err != nil {
		return nil, err
	}
	wanted := strings.ToLower(strings.TrimSpace(identifier))
	var found []cantibeam.Person
	for _, person := range people {
		if strings.ToLower(person.ID) == wanted {
			found = []cantibeam.Person{person}
			break
		}
		if strings.ToLower(strings.TrimSpace(person.Name)) == wanted {
			found = append(found, person)
		}
	}
	switch len(found) {
	case 0:
		return nil, fmt.Errorf("no member of your organisation is called %q. The search command lists who there is", identifier)
	case 1:
	default:
		return nil, fmt.Errorf("%d members are called %q. Use the id the search command shows", len(found), identifier)
	}
	response, err := c.resolved(ctx, &found[0])
	if err != nil || !createChat {
		return response, err
	}
	detail, err := c.session.StartDirect(ctx, &found[0])
	if err != nil {
		return nil, err
	}
	response.Chat = &bridgev2.CreateChatResponse{
		PortalKey:  c.portalKey(&detail.Summary),
		PortalInfo: c.chatInfo(detail),
	}
	return response, nil
}

// GetContactList lists the other members of the organisation.
func (c *Client) GetContactList(ctx context.Context) ([]*bridgev2.ResolveIdentifierResponse, error) {
	return c.SearchUsers(ctx, "")
}

// SearchUsers lists the members whose name holds the query.
func (c *Client) SearchUsers(ctx context.Context, query string) ([]*bridgev2.ResolveIdentifierResponse, error) {
	if c.session == nil {
		return nil, bridgev2.ErrNotLoggedIn
	}
	people, err := c.allPeople(ctx, true)
	if err != nil {
		return nil, err
	}
	query = strings.ToLower(strings.TrimSpace(query))
	var matches []cantibeam.Person
	for _, person := range people {
		if strings.Contains(strings.ToLower(person.Name), query) {
			matches = append(matches, person)
		}
	}
	sort.Slice(matches, func(i, j int) bool { return strings.ToLower(matches[i].Name) < strings.ToLower(matches[j].Name) })
	out := make([]*bridgev2.ResolveIdentifierResponse, 0, len(matches))
	for i := range matches {
		response, err := c.resolved(ctx, &matches[i])
		if err != nil {
			return nil, err
		}
		out = append(out, response)
	}
	return out, nil
}

func (c *Client) resolved(ctx context.Context, person *cantibeam.Person) (*bridgev2.ResolveIdentifierResponse, error) {
	userID := networkid.UserID(person.ID)
	ghost, err := c.main.br.GetGhostByID(ctx, userID)
	if err != nil {
		return nil, err
	}
	return &bridgev2.ResolveIdentifierResponse{
		Ghost:    ghost,
		UserID:   userID,
		UserInfo: c.userInfo(person.ID, person.Name, person.PhotoVersion),
	}, nil
}
