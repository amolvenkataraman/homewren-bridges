// SPDX-License-Identifier: AGPL-3.0-or-later

// Package discordapi is a small hand-written client for the parts of the
// Discord API a bridge bot needs: the Gateway (v10, JSON, no compression)
// and REST (messages, reactions, webhooks, attachments), with Discord's rate
// limits respected.
package discordapi

import (
	"encoding/json"
	"time"
)

// Gateway intents the bridge asks for.
const (
	IntentGuilds                = 1 << 0
	IntentGuildMessages         = 1 << 9
	IntentGuildMessageReactions = 1 << 10
	IntentDirectMessages        = 1 << 12
	IntentDirectMessageReact    = 1 << 13
	IntentMessageContent        = 1 << 15 // privileged: switch it on in the developer portal

	BridgeIntents = IntentGuilds | IntentGuildMessages | IntentGuildMessageReactions |
		IntentDirectMessages | IntentDirectMessageReact | IntentMessageContent
)

// Channel types the bridge knows.
const (
	ChannelText         = 0
	ChannelDM           = 1
	ChannelAnnouncement = 5
)

// JSON error codes the bridge acts on.
const (
	CodeUnknownChannel = 10003
	CodeUnknownMember  = 10007
	CodeUnknownUser    = 10013
	CodeMissingAccess  = 50001
	CodeCannotDM       = 50007 // DMs closed, or no server shared with the bot
)

// Gateway opcodes.
const (
	OpDispatch       = 0
	OpHeartbeat      = 1
	OpIdentify       = 2
	OpResume         = 6
	OpReconnect      = 7
	OpInvalidSession = 9
	OpHello          = 10
	OpHeartbeatACK   = 11
)

// Message types the bridge relays.
const (
	MessageDefault = 0
	MessageReply   = 19
)

// Payload is one Gateway frame.
type Payload struct {
	Op int             `json:"op"`
	D  json.RawMessage `json:"d,omitempty"`
	S  *int64          `json:"s,omitempty"`
	T  string          `json:"t,omitempty"`
}

type User struct {
	ID         string `json:"id"`
	Username   string `json:"username"`
	GlobalName string `json:"global_name,omitempty"`
	Avatar     string `json:"avatar,omitempty"`
	Bot        bool   `json:"bot,omitempty"`
}

// Name is how Discord shows the user when there's no server nickname.
func (u User) Name() string {
	if u.GlobalName != "" {
		return u.GlobalName
	}
	return u.Username
}

type Member struct {
	User *User  `json:"user,omitempty"`
	Nick string `json:"nick,omitempty"`
}

type Attachment struct {
	ID          string `json:"id"`
	Filename    string `json:"filename"`
	Size        int64  `json:"size"`
	URL         string `json:"url"`
	ContentType string `json:"content_type,omitempty"`
}

type MessageReference struct {
	MessageID string `json:"message_id,omitempty"`
	ChannelID string `json:"channel_id,omitempty"`
	GuildID   string `json:"guild_id,omitempty"`
}

type StickerItem struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type Message struct {
	ID               string            `json:"id"`
	ChannelID        string            `json:"channel_id"`
	GuildID          string            `json:"guild_id,omitempty"`
	Author           User              `json:"author"`
	Member           *Member           `json:"member,omitempty"`
	Content          string            `json:"content"`
	Timestamp        time.Time         `json:"timestamp"`
	EditedTimestamp  *time.Time        `json:"edited_timestamp,omitempty"`
	Attachments      []Attachment      `json:"attachments"`
	Mentions         []User            `json:"mentions,omitempty"`
	MessageReference *MessageReference `json:"message_reference,omitempty"`
	WebhookID        string            `json:"webhook_id,omitempty"`
	Type             int               `json:"type"`
	StickerItems     []StickerItem     `json:"sticker_items,omitempty"`
}

// MessageUpdate is MESSAGE_UPDATE: fields may be missing.
type MessageUpdate struct {
	ID        string  `json:"id"`
	ChannelID string  `json:"channel_id"`
	Author    *User   `json:"author,omitempty"`
	Content   *string `json:"content,omitempty"`
	WebhookID string  `json:"webhook_id,omitempty"`
	Mentions  []User  `json:"mentions,omitempty"`
}

type MessageDelete struct {
	ID        string `json:"id"`
	ChannelID string `json:"channel_id"`
	GuildID   string `json:"guild_id,omitempty"`
}

type MessageDeleteBulk struct {
	IDs       []string `json:"ids"`
	ChannelID string   `json:"channel_id"`
}

type Emoji struct {
	ID   string `json:"id,omitempty"`
	Name string `json:"name"`
}

type Reaction struct {
	UserID    string  `json:"user_id"`
	ChannelID string  `json:"channel_id"`
	MessageID string  `json:"message_id"`
	GuildID   string  `json:"guild_id,omitempty"`
	Member    *Member `json:"member,omitempty"`
	Emoji     Emoji   `json:"emoji"`
}

type Channel struct {
	ID         string `json:"id"`
	Type       int    `json:"type"`
	GuildID    string `json:"guild_id,omitempty"`
	Name       string `json:"name,omitempty"`
	Recipients []User `json:"recipients,omitempty"` // DM channels
}

// GuildText reports a text or announcement channel in a server.
func (c Channel) GuildText() bool {
	return c.GuildID != "" && (c.Type == ChannelText || c.Type == ChannelAnnouncement)
}

type Guild struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Channels []Channel `json:"channels,omitempty"`
}

type Ready struct {
	V                int     `json:"v"`
	User             User    `json:"user"`
	SessionID        string  `json:"session_id"`
	ResumeGatewayURL string  `json:"resume_gateway_url"`
	Guilds           []Guild `json:"guilds"`
}

type Webhook struct {
	ID        string `json:"id"`
	Type      int    `json:"type"`
	ChannelID string `json:"channel_id"`
	Name      string `json:"name"`
	Token     string `json:"token,omitempty"`
	User      *User  `json:"user,omitempty"`
}

// AllowedMentions limits who a message pings. The bridge pings nobody:
// HCP text such as "@everyone" must not page a whole Discord server.
type AllowedMentions struct {
	Parse []string `json:"parse"`
}

// File is an attachment to upload.
type File struct {
	Name string
	Type string
	Data []byte
}

// Send is what the bridge posts: as the bot to a channel, or through a webhook.
type Send struct {
	Content         string            `json:"content"`
	Username        string            `json:"username,omitempty"`   // webhooks only
	AvatarURL       string            `json:"avatar_url,omitempty"` // webhooks only
	AllowedMentions *AllowedMentions  `json:"allowed_mentions,omitempty"`
	Reference       *MessageReference `json:"message_reference,omitempty"` // bot messages only
	Attachments     []map[string]any  `json:"attachments,omitempty"`
	Files           []File            `json:"-"`
}
