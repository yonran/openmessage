package client

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
	"go.mau.fi/util/exhttp"
)

// RequestTimeout bounds how long libgm waits for the phone to answer after
// Google's relay accepts a request (configured via gm.SetResponseHardTimeout).
// It stays well inside the outbox dispatcher's 60 s transport call bound
// (internal/messaging) and the Google supervisor's 75 s probe timeout so an
// unanswered GetConversation, MarkRead, SendMessage, SendReaction, or probe
// returns libgm.ErrPhoneNotResponding before the outer bound expires.
const RequestTimeout = 35 * time.Second

// WholeCallTimeout bounds a single adapter-managed libgm RPC (HTTP relay POST
// plus phone wait) via context.WithTimeout so even a slow relay POST followed
// by a silent phone still finishes strictly inside the outbox dispatcher's
// 60 s transport call bound with margin. Because WholeCallTimeout exceeds
// RequestTimeout, normal silent-phone calls hit libgm.ErrPhoneNotResponding
// naturally at RequestTimeout first.
const WholeCallTimeout = RequestTimeout + 10*time.Second

// passiveMode reports whether OpenMessage should connect Google Messages as a
// permanently backgrounded web tab (libgm.Client.DontMarkActive): it keeps
// receiving over the long-poll but never asserts foreground/active presence, so
// Google keeps delivering notifications to the phone instead of suppressing
// them for an "active web client". Opt-in via OPENMESSAGE_PASSIVE=1.
func passiveMode() bool {
	return strings.TrimSpace(os.Getenv("OPENMESSAGE_PASSIVE")) == "1"
}

// inactiveMode reports whether the periodic ditto-activity ping should report
// isActive=false (libgm.Client.ReportInactive) instead of true. The real web
// client reports false when backgrounded, which is what makes Google keep
// notifying the phone; this is the runtime lever for that. Opt-in via
// OPENMESSAGE_INACTIVE=1. Keep OPENMESSAGE_PASSIVE off — the ping must still run.
func inactiveMode() bool {
	return strings.TrimSpace(os.Getenv("OPENMESSAGE_INACTIVE")) == "1"
}

// noPingsMode suppresses the periodic ditto-activity ping entirely while
// keeping SetActiveSession-on-connect and libgm's reassert-on-reopen — the
// backgrounded-web-tab replica (libgm.Client.SkipDittoPings). Measured live
// (labnotebook runs J-R): pinging isActive=true re-suppresses the phone's
// rings every minute; pinging isActive=false revokes stream fan-out. A real
// backgrounded tab sends neither. Opt-in via OPENMESSAGE_NO_PINGS=1;
// overrides OPENMESSAGE_INACTIVE (no ping is sent to carry it).
func noPingsMode() bool {
	return strings.TrimSpace(os.Getenv("OPENMESSAGE_NO_PINGS")) == "1"
}

// receiveIdleTimeout overrides libgm's ReceiveMessages idle deadline (the dead-
// stream detector). OPENMESSAGE_RECEIVE_IDLE_SECS in seconds; 0/unset = libgm
// default (30s). Set low only to force-exercise the reconnect path in tests.
func receiveIdleTimeout() time.Duration {
	if v := strings.TrimSpace(os.Getenv("OPENMESSAGE_RECEIVE_IDLE_SECS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return time.Duration(n) * time.Second
		}
	}
	return 0
}

type Client struct {
	GM     *libgm.Client
	Logger zerolog.Logger
}

// httpSettings mirrors the fork's HTTP client timeouts: 2-minute whole-request
// timeout (GlobalTimeout, covering stalled response bodies), 10 s TCP dialer
// installed via WithDialTimeout, 10 s TLS handshake, 20 s response-header
// timeout, and 90 s idle connection timeout. libgm's NewClient derives its
// long-poll client with WithGlobalTimeout(30 * time.Minute).
var httpSettings = exhttp.ClientSettings{
	GlobalTimeout:         2 * time.Minute,
	TLSHandshakeTimeout:   10 * time.Second,
	ResponseHeaderTimeout: 20 * time.Second,
	IdleConnTimeout:       90 * time.Second,
}.WithDialTimeout(10 * time.Second)

func newGMClient(authData *libgm.AuthData, pushKeys *libgm.PushKeys, logger zerolog.Logger) *libgm.Client {
	cli := libgm.NewClient(authData, pushKeys, logger, httpSettings)
	cli.SetResponseHardTimeout(RequestTimeout)
	if d := receiveIdleTimeout(); d > 0 {
		cli.ReceiveIdleTimeout = d
	}
	return cli
}

func NewFromSession(sessionData *SessionData, logger zerolog.Logger) (*Client, error) {
	authData := libgm.NewAuthData()
	if err := json.Unmarshal(sessionData.AuthDataJSON, authData); err != nil {
		return nil, fmt.Errorf("unmarshal auth data: %w", err)
	}

	var pushKeys *libgm.PushKeys
	if len(sessionData.PushKeysJSON) > 0 {
		pushKeys = &libgm.PushKeys{}
		if err := json.Unmarshal(sessionData.PushKeysJSON, pushKeys); err != nil {
			return nil, fmt.Errorf("unmarshal push keys: %w", err)
		}
	}

	cli := newGMClient(authData, pushKeys, logger)
	cli.DontMarkActive = passiveMode()
	cli.ReportInactive = inactiveMode()
	cli.SkipDittoPings = noPingsMode()
	return &Client{GM: cli, Logger: logger}, nil
}

func NewForPairing(logger zerolog.Logger) *Client {
	authData := libgm.NewAuthData()
	cli := newGMClient(authData, nil, logger)
	return &Client{GM: cli, Logger: logger}
}

func (c *Client) SessionData() (*SessionData, error) {
	authJSON, err := json.Marshal(c.GM.AuthData)
	if err != nil {
		return nil, fmt.Errorf("marshal auth data: %w", err)
	}
	var pushJSON json.RawMessage
	if c.GM.PushKeys != nil {
		pushJSON, err = json.Marshal(c.GM.PushKeys)
		if err != nil {
			return nil, fmt.Errorf("marshal push keys: %w", err)
		}
	}
	return &SessionData{
		AuthDataJSON: authJSON,
		PushKeysJSON: pushJSON,
	}, nil
}

// ExtractMessageBody extracts text content from a protobuf Message.
func ExtractMessageBody(msg *gmproto.Message) string {
	for _, info := range msg.GetMessageInfo() {
		if mc := info.GetMessageContent(); mc != nil {
			return mc.GetContent()
		}
	}
	return ""
}

// MediaInfo holds extracted media metadata from a protobuf Message.
type MediaInfo struct {
	MediaID                string
	MimeType               string
	MediaName              string
	DecryptionKey          []byte
	Size                   int64
	ThumbnailMediaID       string
	ThumbnailDecryptionKey []byte
	InlineData             []byte // Inline thumbnail bytes from mediaData field
}

// ExtractMediaInfo extracts media content from a protobuf Message.
// Returns nil if the message has no media attachment.
// Falls back to thumbnail or inline data when full-size MediaID is unavailable.
func ExtractMediaInfo(msg *gmproto.Message) *MediaInfo {
	for _, info := range msg.GetMessageInfo() {
		if mc := info.GetMediaContent(); mc != nil {
			mime := mc.GetMimeType()
			if mime == "" {
				switch {
				case mc.GetFormat() >= 1 && mc.GetFormat() <= 7:
					mime = "image/jpeg"
				default:
					mime = "application/octet-stream"
				}
			}

			mi := &MediaInfo{
				MediaID:                mc.GetMediaID(),
				MimeType:               mime,
				MediaName:              mc.GetMediaName(),
				DecryptionKey:          mc.GetDecryptionKey(),
				Size:                   mc.GetSize(),
				ThumbnailMediaID:       mc.GetThumbnailMediaID(),
				ThumbnailDecryptionKey: mc.GetThumbnailDecryptionKey(),
				InlineData:             mc.GetMediaData(),
			}

			// If no full-size MediaID, fall back to thumbnail
			if mi.MediaID == "" && mi.ThumbnailMediaID != "" {
				mi.MediaID = mi.ThumbnailMediaID
				mi.DecryptionKey = mi.ThumbnailDecryptionKey
			}

			return mi
		}
	}
	return nil
}

// Reaction holds an emoji, how many people reacted with it, and the participant
// IDs of those reactors. Actors are Google Messages participant IDs that resolve
// to names via the conversation's participant list (see SmallInfo.ParticipantID).
type Reaction struct {
	Emoji  string   `json:"emoji"`
	Count  int      `json:"count"`
	Actors []string `json:"actors,omitempty"`
}

// ExtractReactions extracts reaction data from a protobuf Message.
// Returns nil if there are no reactions.
func ExtractReactions(msg *gmproto.Message) []Reaction {
	entries := msg.GetReactions()
	if len(entries) == 0 {
		return nil
	}
	var reactions []Reaction
	for _, entry := range entries {
		if data := entry.GetData(); data != nil {
			emoji := data.GetUnicode()
			if emoji == "" {
				continue
			}
			participantIDs := entry.GetParticipantIDs()
			reactions = append(reactions, Reaction{
				Emoji:  emoji,
				Count:  len(participantIDs),
				Actors: participantIDs,
			})
		}
	}
	if len(reactions) == 0 {
		return nil
	}
	return reactions
}

// ExtractReplyToID extracts the replied-to message ID, if any.
func ExtractReplyToID(msg *gmproto.Message) string {
	if rm := msg.GetReplyMessage(); rm != nil {
		return rm.GetMessageID()
	}
	return ""
}

// ExtractSenderInfo gets the sender name and number from a Message.
func ExtractSenderInfo(msg *gmproto.Message) (name, number string) {
	if p := msg.GetSenderParticipant(); p != nil {
		name = p.GetFullName()
		if name == "" {
			name = p.GetFirstName()
		}
		if id := p.GetID(); id != nil {
			number = id.GetNumber()
		}
		if number == "" {
			number = p.GetFormattedNumber()
		}
	}
	return
}

// UnknownMessageStatus is the status recorded for a Google message whose frame
// carries no MessageStatus.
const UnknownMessageStatus = "unknown"

// MessageStatusString returns the status string recorded for a Google message:
// the MessageStatus enum name, or UnknownMessageStatus when the frame has none.
// The empty-stub policy (db.IsEmptyStubMessage) reads this string, so the
// legacy live and backfill paths and the v2 decoder all derive it here; a
// separate default on any one path makes them disagree on which contentless
// messages to drop.
func MessageStatusString(msg *gmproto.Message) string {
	if ms := msg.GetMessageStatus(); ms != nil {
		return ms.GetStatus().String()
	}
	return UnknownMessageStatus
}

// MessageIsFromMe infers whether a Google Messages/RCS message was sent by the
// local account. Historical backfill messages sometimes omit sender participant
// metadata even when the message status is clearly outgoing.
func MessageIsFromMe(msg *gmproto.Message) bool {
	if msg == nil {
		return false
	}
	if p := msg.GetSenderParticipant(); p != nil && p.GetIsMe() {
		return true
	}
	if ms := msg.GetMessageStatus(); ms != nil {
		return strings.HasPrefix(ms.GetStatus().String(), "OUTGOING")
	}
	return false
}
