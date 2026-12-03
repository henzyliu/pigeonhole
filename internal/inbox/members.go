package inbox

import (
	"context"
	"errors"
	"fmt"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/id"
)

// GroupMembers lists the people in a group other than you, by name, and
// which of them can be messaged on their own.
func (s *Service) GroupMembers(ctx context.Context, roomID string) ([]Member, error) {
	members, err := s.ChatMembers(ctx, roomID)
	if err != nil {
		return nil, err
	}
	n, err := s.roomNetwork(ctx, roomID)
	if err != nil {
		return nil, err
	}
	for i := range members {
		ghost, ok := n.MX.ParseGhostMXID(id.UserID(members[i].UserID))
		members[i].CanMessage = ok && (canStartFromGroup(n.ID) || s.existingDM(ctx, n, ghost) != "")
	}
	return members, nil
}

// canStartFromGroup is whether a new chat with someone can be started from
// a group they're in. Elsewhere only chats you already have are opened:
// Discord can flag accounts that message strangers, and on the others a
// member's ID isn't always one a chat can be started with.
func canStartFromGroup(network string) bool {
	return network == "messenger" || network == "instagram"
}

// OpenMemberChat returns the one-to-one chat with someone in a group,
// starting it where that's possible (see canStartFromGroup).
func (s *Service) OpenMemberChat(ctx context.Context, roomID, userID string) (string, error) {
	n, err := s.roomNetwork(ctx, roomID)
	if err != nil {
		return "", err
	}
	ghost, ok := n.MX.ParseGhostMXID(id.UserID(userID))
	if !ok {
		return "", errors.New("that person can't be messaged from here")
	}
	if existing := s.existingDM(ctx, n, ghost); existing != "" {
		return existing, nil
	}
	if !canStartFromGroup(n.ID) {
		return "", fmt.Errorf("starting a chat from a group isn't supported on %s", n.Name)
	}
	portal, err := n.Bridge.GetPortalByMXID(ctx, id.RoomID(roomID))
	if err != nil {
		return "", err
	} else if portal == nil {
		return "", errors.New("chat not found")
	}
	login, err := s.portalLogin(ctx, n, portal)
	if err != nil {
		return "", err
	}
	return s.OpenChat(ctx, n.ID, string(login), string(ghost))
}

// portalLogin is the account a chat belongs to.
func (s *Service) portalLogin(ctx context.Context, n *Network, portal *bridgev2.Portal) (networkid.UserLoginID, error) {
	if portal.Receiver != "" {
		return portal.Receiver, nil
	}
	logins, err := n.Bridge.GetUserLoginsInPortal(ctx, portal.PortalKey)
	if err != nil {
		return "", err
	} else if len(logins) == 0 {
		return "", fmt.Errorf("no %s account is in this group", n.Name)
	}
	return logins[0].ID, nil
}
