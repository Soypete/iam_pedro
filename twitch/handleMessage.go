package twitchirc

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/Soypete/twitch-llm-bot/ai"
	"github.com/Soypete/twitch-llm-bot/metrics"
	types "github.com/Soypete/twitch-llm-bot/types"
	v2 "github.com/gempir/go-twitch-irc/v2"
)

func cleanMessage(msg v2.PrivateMessage) types.TwitchMessage {
	chat := types.TwitchMessage{
		Username: msg.User.DisplayName,
		Text:     msg.Message,
		// TODO: add an embedding for the message
		Time: time.Now(),
	}

	if strings.HasPrefix(msg.Message, "!") {
		chat.IsCommand = true
	}

	if strings.Contains(msg.User.DisplayName, "RestreamBot") {
		text := strings.ReplaceAll(msg.Message, "]", ":")
		words := strings.Split(text, ":")

		chat.Username = strings.TrimSpace(words[1]) // sets username to the first word after the video source.
		chat.Text = strings.TrimSpace(words[2])     // create a clean message without the video source.
	}
	return chat
}

func needsResponseChat(msg types.TwitchMessage) bool {
	switch {
	case strings.Contains(msg.Text, "pedro"):
		return true
	case strings.Contains(msg.Text, "Pedro"):
		return true
	case strings.Contains(msg.Text, "llm"):
		return true
	case strings.Contains(msg.Text, "LLM"):
		return true
	case strings.Contains(msg.Text, "bot"):
		return true
	default:
		return false
	}
}

func (irc *IRC) HandleChat(ctx context.Context, msg v2.PrivateMessage) {
	chat := cleanMessage(msg)

	// do not persist messages from the Nightbot
	if msg.User.DisplayName == "Nightbot" {
		irc.logger.Debug("ignoring Nightbot message")
		return
	}

	// Fork message to FAQ processor (non-blocking, runs in parallel)
	// This checks if the message matches any FAQ entries and responds automatically
	if irc.faqProcessor != nil && ShouldProcessMessage(msg) {
		metrics.FAQCheckCount.Add(1)
		go irc.faqProcessor.ProcessMessageFromPrivate(ctx, msg)
	}

	// TODO: replace nitbot commands with a classifier model that prompts the LLM
	if strings.Contains(chat.Text, "Pedro") || strings.Contains(chat.Text, "pedro") || strings.Contains(chat.Text, "soy_llm_bot") {
		irc.logger.Debug("processing message that mentions bot")

		// Enqueue the turn and return: the LLM call must not block the
		// go-twitch-irc callback. When the queue is full, drop the message
		// rather than block the callback.
		select {
		case irc.chatTurnCh <- chat:
		default:
			metrics.TwitchChatTurnDroppedCount.Add(1)
			irc.logger.Warn("chat turn queue full, dropping message", "user", chat.Username)
		}
	}
}

// handleChatTurns runs chat turns one at a time, off the IRC callback. It
// stops when ctx is canceled.
func (irc *IRC) handleChatTurns(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			irc.logger.Info("shutting down chat turn worker")
			return
		case chat := <-irc.chatTurnCh:
			// The context may have been canceled while the message sat in
			// the queue; a shutdown is not a turn to run.
			if err := ctx.Err(); err != nil {
				irc.logger.Info("shutting down chat turn worker", "reason", err)
				return
			}
			irc.runChatTurn(ctx, chat)
		}
	}
}

// runChatTurn is one chat turn: persist the message, get the LLM response,
// persist the response, and send it to chat.
func (irc *IRC) runChatTurn(ctx context.Context, chat types.TwitchMessage) {
	messageID, err := irc.db.InsertMessage(ctx, chat)
	if err != nil {
		irc.logger.Error("failed to insert message into types", "error", err.Error())
		return
	}

	irc.logger.Debug("message inserted into types", "messageID", messageID)
	resp, err := irc.llm.SingleMessageResponse(ctx, chat, messageID)
	if err != nil {
		// A shutdown cancel is a normal stop, not a failure.
		if errors.Is(err, context.Canceled) {
			irc.logger.Info("chat turn canceled during shutdown", "messageID", messageID)
			return
		}
		// Logged once by the agent when chat pauses, so not per message.
		if errors.Is(err, ai.ErrChatPaused) {
			irc.logger.Debug("chat is paused, not replying", "messageID", messageID)
			return
		}
		irc.logger.Error("failed to get response from LLM", "error", err.Error(), "messageID", messageID)
		return
	}

	err = irc.db.InsertResponse(ctx, resp, irc.modelName())
	if err != nil {
		irc.logger.Error("failed to insert response into types", "error", err.Error(), "messageID", resp.UUID)
		// continue to send the response even if it fails to insert into the types
	}
	// Don't log the actual response content to protect privacy
	irc.logger.Debug("sending response to Twitch", "messageID", resp.UUID, "responseLength", len(resp.Text))
	// The worker can outlive a reconnect: ConnectIRC swaps the client, so
	// read it through the guarded accessor.
	client := irc.currentClient()
	if client == nil {
		irc.logger.Warn("no IRC client, dropping response", "messageID", resp.UUID)
		return
	}
	client.Say(peteTwitchChannel, resp.Text)
	metrics.TwitchMessageSentCount.Add(1)
}
