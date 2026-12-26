package connector

import (
	"context"
	"fmt"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/ptr"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"

	"github.com/dib0/matrix-cantibeam/pkg/cantibeam"
)

// The power level of a group's admins in its room: enough to rename it.
const adminPowerLevel = 50

// GetChatInfo reads a chat's name and members for its room.
func (c *Client) GetChatInfo(ctx context.Context, portal *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
	if c.session == nil {
		return nil, bridgev2.ErrNotLoggedIn
	}
	detail, err := c.session.Refresh(ctx, string(portal.ID))
	if err != nil {
		return nil, err
	}
	return c.chatInfo(detail), nil
}

// chatInfo describes a chat for its room.
func (c *Client) chatInfo(detail *cantibeam.ConversationDetail) *bridgev2.ChatInfo {
	members := &bridgev2.ChatMemberList{
		IsFull:           true,
		TotalMemberCount: len(detail.Members),
		MemberMap:        bridgev2.ChatMemberMap{},
	}
	direct := detail.Summary.Kind == cantibeam.KindDirect
	for _, member := range detail.Members {
		level := 0
		if member.IsAdmin && !direct {
			level = adminPowerLevel
		}
		members.MemberMap.Set(bridgev2.ChatMember{
			EventSender: c.sender(member.UserID),
			Membership:  event.MembershipJoin,
			PowerLevel:  &level,
			UserInfo:    c.userInfo(member.UserID, member.Name, member.PhotoVersion),
		})
		if direct && member.UserID != c.me {
			members.OtherUserID = networkid.UserID(member.UserID)
		}
	}
	info := &bridgev2.ChatInfo{Members: members}
	if direct {
		// The room of two members takes its name and picture from the other member.
		info.Type = ptr.Ptr(database.RoomTypeDM)
		return info
	}
	info.Type = ptr.Ptr(database.RoomTypeDefault)
	info.Name = ptr.Ptr(detail.Summary.Name)
	topic := ""
	if detail.Summary.ExpiresOn != nil {
		topic = "This group belongs to a service. It disappears on " + *detail.Summary.ExpiresOn + "."
	}
	info.Topic = &topic
	members.PowerLevels = &bridgev2.PowerLevelOverrides{
		Events: map[event.Type]int{event.StateRoomName: adminPowerLevel},
	}
	return info
}

// userInfo describes a member for their Matrix user.
func (c *Client) userInfo(userID, name string, photoVersion int) *bridgev2.UserInfo {
	info := &bridgev2.UserInfo{
		Name:  ptr.Ptr(c.main.Config.FormatDisplayname(name)),
		IsBot: ptr.Ptr(false),
	}
	if photoVersion <= 0 {
		info.Avatar = &bridgev2.Avatar{Remove: true}
		return info
	}
	info.Avatar = &bridgev2.Avatar{
		// The version is part of the id, so a new photo is fetched and the same one is not.
		ID: networkid.AvatarID(fmt.Sprintf("%s:%d", userID, photoVersion)),
		Get: func(ctx context.Context) ([]byte, error) {
			data, _, err := c.api.Photo(ctx, userID, photoVersion)
			return data, err
		},
	}
	return info
}

// GetUserInfo reads a member's name and photo for their Matrix user.
func (c *Client) GetUserInfo(ctx context.Context, ghost *bridgev2.Ghost) (*bridgev2.UserInfo, error) {
	if c.api == nil {
		return nil, bridgev2.ErrNotLoggedIn
	}
	id := string(ghost.ID)
	if id == c.me {
		c.lock.Lock()
		account := c.account
		c.lock.Unlock()
		if account == nil {
			return nil, nil
		}
		return c.userInfo(id, account.Name, account.PhotoVersion), nil
	}
	person, err := c.person(ctx, id)
	if err != nil || person == nil {
		return nil, err
	}
	return c.userInfo(person.ID, person.Name, person.PhotoVersion), nil
}

// person finds a member of the organisation; nil when there is none with this id (any more).
func (c *Client) person(ctx context.Context, id string) (*cantibeam.Person, error) {
	people, err := c.allPeople(ctx, false)
	if err != nil {
		return nil, err
	}
	if person, ok := people[id]; ok {
		return &person, nil
	}
	// Maybe new since the list was read.
	if people, err = c.allPeople(ctx, true); err != nil {
		return nil, err
	}
	if person, ok := people[id]; ok {
		return &person, nil
	}
	return nil, nil
}

// allPeople lists the other members of the organisation. The list is kept for a few minutes; refresh
// reads it again, but not more than twice a minute.
func (c *Client) allPeople(ctx context.Context, refresh bool) (map[string]cantibeam.Person, error) {
	c.lock.Lock()
	age := time.Since(c.peopleAt)
	people := c.people
	c.lock.Unlock()
	if age < peopleInterval && (!refresh || age < 30*time.Second) {
		return people, nil
	}
	choices, err := c.api.Choices(ctx)
	if err != nil {
		if age < 24*time.Hour && len(people) > 0 {
			zerolog.Ctx(ctx).Debug().Err(err).Msg("The members could not be read again; using the list at hand")
			return people, nil
		}
		return nil, err
	}
	people = make(map[string]cantibeam.Person, len(choices.People))
	for _, person := range choices.People {
		people[person.ID] = person
	}
	c.lock.Lock()
	c.people, c.peopleAt = people, time.Now()
	c.lock.Unlock()
	return people, nil
}
