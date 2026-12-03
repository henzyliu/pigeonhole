// Package inbox runs the mautrix network bridges in-process on top of the
// localmx store and exposes a small API for the desktop UI.
package inbox

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	discord "go.mau.fi/mautrix-discord/pkg/connector"
	gmessages "go.mau.fi/mautrix-gmessages/pkg/connector"
	"go.mau.fi/mautrix-meta/pkg/connector"
	"go.mau.fi/mautrix-meta/pkg/igconnector"
	whatsapp "go.mau.fi/mautrix-whatsapp/pkg/connector"
	"go.mau.fi/util/dbutil"
	_ "go.mau.fi/util/dbutil/litestream"
	"go.mau.fi/whatsmeow"
	"gopkg.in/yaml.v3"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/bridgeconfig"
	"maunium.net/go/mautrix/bridgev2/commands"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/status"
	"maunium.net/go/mautrix/id"

	"unified-inbox/internal/localmx"
)

// Me is the local user's ID inside the in-process "homeserver".
var Me = id.NewUserID("me", localmx.ServerName)

type Network struct {
	ID     string
	Name   string
	Bridge *bridgev2.Bridge
	MX     *localmx.Connector
	// started is set once Bridge.Start returns. Until then nothing may load
	// the bridge's users or logins: some connectors (WhatsApp) crash loading
	// a login before they've started, and the bridge then caches the user
	// with no logins, so it starts up as if signed out.
	started atomic.Bool
	// reset keeps connection resets to one at a time; see resetOneAtATime.
	resetLock   sync.Mutex
	resetQueued atomic.Bool
}

// errStarting is returned for actions on a network that hasn't started yet.
type errStarting struct{ name string }

func (e errStarting) Error() string {
	return e.name + " is still starting, try again in a moment"
}

type Service struct {
	Store *localmx.Store
	Log   zerolog.Logger
	// Emit pushes an event to the UI.
	Emit func(name string, data any)
	// OnNotify is called when a new message should raise a desktop alert.
	OnNotify func(Notification)
	// OnSignedOut is called when the network signs an account out (e.g. an
	// expired session), so it needs signing in again.
	OnSignedOut func(network, networkName, accountName string)

	ctx      context.Context
	networks map[string]*Network
	order    []string

	lock sync.Mutex
	// lastReconnect is when every account was last reconnected; see
	// reconnect.go.
	lastReconnect time.Time
	logins        map[string]*pendingLogin

	backfillLock sync.Mutex
	// backfillEnsured remembers chats already given a history task this run.
	backfillEnsured map[string]bool
	states          map[string]status.BridgeState
	// signedOutAlerted holds accounts already alerted about being signed
	// out, until they connect again, so a reconnect attempt that briefly
	// goes through "connecting" doesn't alert twice.
	signedOutAlerted map[string]bool
	// connectedAt is when each account last reported connecting, so a
	// wake-up doesn't reset a network that has just reconnected by itself.
	connectedAt map[string]time.Time
	// autoRetried holds failed messages already retried automatically.
	autoRetried map[id.EventID]bool

	presenceLock sync.Mutex
	// presence holds Discord friends' statuses, by account and then user;
	// see presence.go.
	presence map[string]map[string]string
	// WhatsApp contacts' presence, by contact; the contact of each opened
	// chat, by room; and the connections already watched (wapresence.go).
	waSeen    map[string]Seen
	waRooms   map[string]string
	waWatched map[*whatsmeow.Client]bool
}

func New(dataDir string, log zerolog.Logger) (*Service, error) {
	store, err := localmx.OpenStore(dataDir, Me)
	if err != nil {
		return nil, fmt.Errorf("failed to open inbox store: %w", err)
	}
	s := &Service{
		Store:    store,
		Log:      log,
		networks: make(map[string]*Network),
		logins:   make(map[string]*pendingLogin),
		states:   make(map[string]status.BridgeState),
	}
	store.IsSelf = s.isSelf
	store.Notify = func(change localmx.Change) { s.emit("inbox:change", change) }
	store.OnIncoming = s.onIncoming
	store.OnRetriableFailure = s.onRetriableFailure

	fb := &connector.MetaConnector{}
	if err = loadConfig(connector.ExampleConfig, &fb.Config); err != nil {
		return nil, err
	}
	ig := &igconnector.IGConnector{}
	if err = loadConfig(igconnector.ExampleConfig, &ig.Config); err != nil {
		return nil, err
	}
	if err = s.addNetwork(dataDir, "messenger", "Messenger", fb); err != nil {
		return nil, err
	}
	if err = s.addNetwork(dataDir, "instagram", "Instagram", ig); err != nil {
		return nil, err
	}
	wa, err := whatsAppConnector()
	if err != nil {
		return nil, err
	}
	if err = s.addNetwork(dataDir, "whatsapp", "WhatsApp", wa); err != nil {
		return nil, err
	}
	// Discord uses the bridge's bridgev2 rewrite, not yet released upstream
	// (a copy in third_party, with a hook for friends' online status). Its default config bridges DMs and group DMs only,
	// no servers.
	dc := &discord.DiscordConnector{}
	if err = loadConfig(discord.ExampleConfig, &dc.Config); err != nil {
		return nil, err
	}
	dc.OnEvent = s.onDiscordEvent
	if err = s.addNetwork(dataDir, "discord", "Discord", dc); err != nil {
		return nil, err
	}
	gm, err := googleMessagesConnector()
	if err != nil {
		return nil, err
	}
	if err = s.addNetwork(dataDir, "gmessages", "Google Messages", gm); err != nil {
		return nil, err
	}
	return s, nil
}

// googleMessagesConnector is the Google Messages bridge, which pairs with
// the Messages app on an Android phone like Messages for Web does: sign in
// to Google, then tap the matching emoji on the phone. (Google discontinued
// the QR code pairing.) The phone sends and receives the texts, so it has to
// stay online.
func googleMessagesConnector() (*gmessages.GMConnector, error) {
	gm := &gmessages.GMConnector{}
	if err := loadConfig(gmessages.ExampleConfig, &gm.Config); err != nil {
		return nil, err
	}
	// How this computer is listed under Device pairing on the phone. It
	// pairs as a tablet, which leaves Messages for Web in a browser free.
	gm.Config.DeviceMeta.OS = "Pigeonhole"
	return gm, nil
}

// whatsAppConnector is the WhatsApp bridge with its defaults adjusted for a
// personal inbox.
func whatsAppConnector() (*whatsapp.WhatsAppConnector, error) {
	wa := &whatsapp.WhatsAppConnector{}
	if err := loadConfig(whatsapp.ExampleConfig, &wa.Config); err != nil {
		return nil, err
	}
	// How this computer is listed under Linked Devices on the phone.
	wa.Config.OSName = "Pigeonhole"
	// Prefer the name saved in your contacts, as WhatsApp itself does, and
	// drop the bridge's " (WA)" suffix.
	wa.Config.DisplaynameTemplate = `{{or .FullName .BusinessName .PushName .Phone .RedactedPhone "Unknown user"}}`
	// Status updates would otherwise show up as a chat.
	wa.Config.EnableStatusBroadcast = false
	return wa, wa.Config.PostProcess()
}

// loadConfig fills a connector config with the defaults from its example YAML.
func loadConfig(example string, into any) error {
	return yaml.Unmarshal([]byte(example), into)
}

func bridgeConfig() *bridgeconfig.BridgeConfig {
	return &bridgeconfig.BridgeConfig{
		CommandPrefix:         "!inbox",
		PrivateChatPortalMeta: true,
		// Logging out yourself removes that account's chats from this computer
		// (they stay on the network). Being signed out by the network, e.g. an
		// expired session, keeps them so reconnecting picks up where it left off.
		CleanupOnLogout: bridgeconfig.CleanupOnLogouts{
			Enabled: true,
			Manual: bridgeconfig.CleanupOnLogout{
				Private:        bridgeconfig.CleanupActionDelete,
				Relayed:        bridgeconfig.CleanupActionDelete,
				SharedNoUsers:  bridgeconfig.CleanupActionDelete,
				SharedHasUsers: bridgeconfig.CleanupActionDelete,
			},
			BadCredentials: bridgeconfig.CleanupOnLogout{
				Private:        bridgeconfig.CleanupActionNothing,
				Relayed:        bridgeconfig.CleanupActionNothing,
				SharedNoUsers:  bridgeconfig.CleanupActionNothing,
				SharedHasUsers: bridgeconfig.CleanupActionNothing,
			},
		},
		Permissions: bridgeconfig.PermissionConfig{
			"*": &bridgeconfig.Permissions{SendEvents: true, Commands: true, Login: true, DoublePuppet: true, Admin: true},
		},
		Backfill: bridgeconfig.BackfillConfig{
			Enabled:              true,
			MaxInitialMessages:   50,
			MaxCatchupMessages:   500,
			UnreadHoursThreshold: 720,
			// The queue loads older history in the background. Messenger's
			// encrypted (personal) chats can *only* be backfilled this way.
			// Ten batches of 100 caps it at ~1000 older messages per chat.
			Queue: bridgeconfig.BackfillQueueConfig{
				Enabled:    true,
				BatchSize:  100,
				BatchDelay: 20,
				MaxBatches: 10,
			},
		},
	}
}

func (s *Service) addNetwork(dataDir, netID, name string, network bridgev2.NetworkConnector) error {
	log := s.Log.With().Str("network", netID).Logger()
	// The owner name predates the Pigeonhole rename. dbutil refuses to open a
	// database owned by a different name, so it must stay as-is.
	db, err := dbutil.NewFromConfig("unified-inbox-"+netID, dbutil.Config{
		PoolConfig: dbutil.PoolConfig{
			Type:         "sqlite3-fk-wal",
			URI:          "file:" + filepath.Join(dataDir, netID+".db") + "?_txlock=immediate",
			MaxOpenConns: 5,
			MaxIdleConns: 1,
		},
	}, dbutil.ZeroLogger(log.With().Str("db_section", "main").Logger()))
	if err != nil {
		return fmt.Errorf("failed to open %s database: %w", netID, err)
	}
	mx := localmx.NewConnector(s.Store, netID)
	mx.OnBridgeState = s.onBridgeState
	br := bridgev2.NewBridge("", db, log, bridgeConfig(), mx, network, commands.NewProcessor)
	s.networks[netID] = &Network{ID: netID, Name: name, Bridge: br, MX: mx}
	s.order = append(s.order, netID)
	return nil
}

// Start connects every saved account. It blocks until all bridges are up.
func (s *Service) Start(ctx context.Context) error {
	// Login processes log through the context, so attach the logger here or
	// their messages (which explain why Meta rejected a login) are dropped.
	s.ctx = s.Log.WithContext(ctx)
	ctx = s.ctx
	go s.watchForWake(ctx)
	for _, netID := range s.order {
		n := s.networks[netID]
		if err := n.Bridge.Start(ctx); err != nil {
			return fmt.Errorf("failed to start %s: %w", n.Name, err)
		}
		n.started.Store(true)
		if _, err := n.Bridge.GetUserByMXID(ctx, Me); err != nil {
			return fmt.Errorf("failed to create %s user: %w", n.Name, err)
		}
		// Show each account as soon as its network is up.
		s.emit("inbox:accounts", nil)
		if err := s.queueMissingBackfill(ctx, n); err != nil {
			s.Log.Warn().Err(err).Str("network", netID).Msg("Failed to queue history backfill")
		}
	}
	go s.backfillCheckLoop(ctx)
	s.emit("inbox:accounts", nil)
	return nil
}

// queueMissingBackfill makes sure every chat has a history backfill task.
// Bridges only create tasks for chats created while the queue is enabled, and
// Messenger only queues encrypted history at the moment the PIN is entered,
// so chats synced before then would otherwise never load older messages.
// Chats whose task already finished are left alone.
func (s *Service) queueMissingBackfill(ctx context.Context, n *Network) error {
	user, err := n.Bridge.GetUserByMXID(ctx, Me)
	if err != nil {
		return err
	}
	queued := 0
	s.backfillLock.Lock()
	defer s.backfillLock.Unlock()
	if s.backfillEnsured == nil {
		s.backfillEnsured = make(map[string]bool)
	}
	for _, login := range user.GetUserLogins() {
		userPortals, err := n.Bridge.DB.UserPortal.GetAllForLogin(ctx, login.UserLogin)
		if err != nil {
			return err
		}
		for _, up := range userPortals {
			portal, err := n.Bridge.GetExistingPortalByKey(ctx, up.Portal)
			if err != nil {
				return err
			} else if portal == nil || portal.MXID == "" || portal.RoomType == database.RoomTypeSpace {
				continue
			}
			key := n.ID + "/" + string(login.ID) + "/" + string(portal.ID) + "/" + string(portal.Receiver)
			if s.backfillEnsured[key] {
				continue
			}
			if err = n.Bridge.DB.BackfillTask.EnsureExists(ctx, portal.PortalKey, login.ID); err != nil {
				return err
			}
			if err = s.prioritizeIfEmpty(ctx, n, portal.PortalKey, portal.MXID); err != nil {
				return err
			}
			s.backfillEnsured[key] = true
			queued++
		}
	}
	if queued > 0 {
		s.Log.Info().Str("network", n.ID).Int("chats", queued).Msg("Ensured history backfill tasks")
		n.Bridge.WakeupBackfillQueue()
	}
	return nil
}

// prioritizeIfEmpty moves a chat to the front of the backfill queue if it has
// no messages at all yet and its task hasn't started. The queue serves the
// longest-waiting task first, so otherwise chats that already show recent
// messages (from the initial sync) can hold up chats that show nothing, like
// Messenger's encrypted personal chats, whose history only comes from here.
func (s *Service) prioritizeIfEmpty(ctx context.Context, n *Network, key networkid.PortalKey, roomID id.RoomID) error {
	var hasMessages bool
	err := s.Store.DB.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM events WHERE room_id=?)", roomID).Scan(&hasMessages)
	if err != nil || hasMessages {
		return err
	}
	task, err := n.Bridge.DB.BackfillTask.GetNextForPortal(ctx, key, false)
	if err != nil || task == nil || task.BatchCount > 0 || !task.DispatchedAt.IsZero() {
		return err
	}
	task.NextDispatchMinTS = time.Unix(0, 0)
	return n.Bridge.DB.BackfillTask.Upsert(ctx, task)
}

// backfillCheckInterval is how often chats created since the last check (by a
// new login, thread paging, or a new conversation) get a history task.
const backfillCheckInterval = 2 * time.Minute

// backfillCheckLoop re-runs queueMissingBackfill periodically. Chats can
// appear well after startup: a new login syncs its chat list in the
// background, and Messenger only queues encrypted history for chats that
// already exist when the PIN is entered.
func (s *Service) backfillCheckLoop(ctx context.Context) {
	ticker := time.NewTicker(backfillCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.queueMissingBackfillEverywhere(ctx)
		}
	}
}

func (s *Service) queueMissingBackfillEverywhere(ctx context.Context) {
	for _, netID := range s.order {
		if err := s.queueMissingBackfill(ctx, s.networks[netID]); err != nil {
			s.Log.Warn().Err(err).Str("network", netID).Msg("Failed to queue history backfill")
		}
	}
}

func (s *Service) Stop() {
	for _, n := range s.networks {
		n.Bridge.Stop()
	}
	_ = s.Store.DB.Close()
}

func (s *Service) emit(name string, data any) {
	if s.Emit != nil {
		s.Emit(name, data)
	}
}

// isSelf reports whether a ghost belongs to one of the local user's own
// accounts (Meta uses the same ID for the login and the user's ghost).
func (s *Service) isSelf(userID id.UserID) bool {
	for _, n := range s.networks {
		if ghostID, ok := n.MX.ParseGhostMXID(userID); ok {
			return n.Bridge.GetCachedUserLoginByID(networkid.UserLoginID(ghostID)) != nil
		}
	}
	return false
}

func (s *Service) onBridgeState(network string, state status.BridgeState) {
	if state.RemoteID == "" {
		return
	}
	key := network + "/" + string(state.RemoteID)
	s.lock.Lock()
	s.states[key] = state
	alert := false
	switch {
	case state.StateEvent == status.StateConnected:
		delete(s.signedOutAlerted, key)
		if s.connectedAt == nil {
			s.connectedAt = make(map[string]time.Time)
		}
		s.connectedAt[key] = time.Now()
	case needsLogin(state) && !s.signedOutAlerted[key]:
		if s.signedOutAlerted == nil {
			s.signedOutAlerted = make(map[string]bool)
		}
		s.signedOutAlerted[key] = true
		alert = true
	}
	s.lock.Unlock()
	if alert && s.OnSignedOut != nil {
		name := state.RemoteName
		if name == "" {
			name = string(state.RemoteID)
		}
		s.OnSignedOut(network, s.networks[network].Name, name)
	}
	s.emit("inbox:accounts", nil)
	// Statuses only show while their Discord account is connected.
	if network == "discord" {
		s.emit("inbox:change", localmx.Change{Kind: "presence"})
	}
}

// needsLogin reports whether an account's state means the network signed
// it out, rather than a connection problem that sorts itself out. (Logging
// out yourself is StateLoggedOut, and removes the account.)
func needsLogin(state status.BridgeState) bool {
	return state.StateEvent == status.StateBadCredentials
}

// network returns a started network; see Network.started.
func (s *Service) network(netID string) (*Network, error) {
	n, ok := s.networks[netID]
	if !ok {
		return nil, fmt.Errorf("unknown network %q", netID)
	} else if !n.started.Load() {
		return nil, errStarting{n.Name}
	}
	return n, nil
}
