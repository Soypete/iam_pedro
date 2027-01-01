package twitchchat

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Soypete/twitch-llm-bot/ai"
	"github.com/Soypete/twitch-llm-bot/internal/pedro"
	"github.com/Soypete/twitch-llm-bot/metrics"
	"github.com/Soypete/twitch-llm-bot/types"
	"github.com/google/uuid"
	"github.com/haikeilabs/agentware/go/llm"
)

const (
	maxHistoryMessages = 10
	maxResponseChars   = 500
)

// appendHistory adds messages to the rolling chat history, keeping only the
// most recent maxHistoryMessages entries.
func (c *Client) appendHistory(msgs ...llm.Message) {
	c.historyMu.Lock()
	defer c.historyMu.Unlock()
	c.chatHistory = append(c.chatHistory, msgs...)
	if len(c.chatHistory) > maxHistoryMessages {
		c.chatHistory = c.chatHistory[len(c.chatHistory)-maxHistoryMessages:]
	}
}

// snapshotHistory returns a copy of the rolling chat history.
func (c *Client) snapshotHistory() []llm.Message {
	c.historyMu.Lock()
	defer c.historyMu.Unlock()
	history := make([]llm.Message, len(c.chatHistory))
	copy(history, c.chatHistory)
	return history
}

// SingleMessageResponse is a response from the LLM model to a single
// message, with the rolling chat history as context. It has four
// outcomes: a normal reply (or a short apology for a turn failure, a
// backend outage, or an empty response) with a nil error; the raw
// context.Canceled error when the context is canceled during shutdown;
// ai.ErrChatPaused, with no model called, while there is no active Kei model
// profile; or an infrastructure error for anything else.
func (c *Client) SingleMessageResponse(ctx context.Context, msg types.TwitchMessage, messageID uuid.UUID) (types.TwitchMessage, error) {
	c.logger.Debug("processing single message response", "messageID", messageID)

	// Build user message from the chat message
	userMessage := fmt.Sprintf("%s: %s", msg.Username, msg.Text)

	// Build system prompt with optional stream context addendum
	now := time.Now().Format(time.DateOnly)
	systemPrompt := fmt.Sprintf(ai.PedroPrompt, now)
	if c.streamConfig != "" && c.streamAddendum != "" {
		systemPrompt += c.streamAddendum
		c.logger.Debug("using stream context enhanced prompt", "streamConfig", c.streamConfig)
	}

	// Pedro's Kei identity (subject and source) comes from the agent's
	// config; the viewer is audit metadata only, never the caller.
	text, err := c.agent.Chat(ctx, pedro.ChatRequest{
		SystemPrompt: systemPrompt,
		UserMessage:  userMessage,
		History:      c.snapshotHistory(),
		SessionID:    messageID.String(),
		Viewer:       msg.Username,
	})
	if err != nil {
		// A shutdown cancel is a normal stop, not a failure: count
		// nothing and let the caller log it.
		if errors.Is(err, context.Canceled) {
			return types.TwitchMessage{}, err
		}
		// Paused is a state, not a failure: no apology and no count.
		if errors.Is(err, pedro.ErrChatPaused) {
			return types.TwitchMessage{}, fmt.Errorf("%w: no active kei model profile", ai.ErrChatPaused)
		}
		// A backend outage is an infrastructure failure (log at Error,
		// count it as a failed generation), but the viewer still gets an
		// apology instead of silence.
		if errors.Is(err, pedro.ErrBackendUnavailable) {
			c.logger.Error("model backend unavailable, sending apology", "error", err.Error(), "messageID", messageID)
			metrics.FailedLLMGenCount.Add(1)
			metrics.TwitchChatTurnApologyCount.Add(1)
			return types.TwitchMessage{
				Text: "sorry, that one got away from me soypet2ConfusedPedro",
				UUID: messageID,
			}, nil
		}
		// A turn that fails in a way the viewer caused or that is merely
		// slow gets a short apology, not silence.
		if pedro.IsTurnFailure(err) {
			c.logger.Warn("chat turn failed, sending apology", "error", err.Error(), "messageID", messageID)
			metrics.TwitchChatTurnApologyCount.Add(1)
			return types.TwitchMessage{
				Text: "sorry, that one got away from me soypet2ConfusedPedro",
				UUID: messageID,
			}, nil
		}
		c.logger.Error("failed to generate response", "error", err.Error(), "messageID", messageID)
		metrics.FailedLLMGenCount.Add(1)
		return types.TwitchMessage{}, err
	}

	prompt := ai.CleanResponse(text)
	if prompt == "" {
		c.logger.Warn("empty response from LLM", "messageID", messageID)
		metrics.EmptyLLMResponseCount.Add(1)
		metrics.TwitchChatTurnApologyCount.Add(1)
		// We are trying to tag the user to get them to try again with a better prompt.
		return types.TwitchMessage{
			Text: fmt.Sprintf("sorry, I cannot respond to @%s. Please try again", msg.Username),
			UUID: messageID,
		}, nil
	}
	prompt = strings.TrimSpace(ai.TruncateRunes(prompt, maxResponseChars))

	// Add the exchange to chat history
	c.appendHistory(
		llm.Message{Role: llm.RoleUser, Content: userMessage},
		llm.Message{Role: llm.RoleAssistant, Content: prompt},
	)

	c.logger.Debug("successful response generation", "messageID", messageID, "messageLength", len(prompt))
	metrics.SuccessfulLLMGenCount.Add(1)
	return types.TwitchMessage{
		Text: prompt,
		UUID: messageID,
	}, nil
}

// End20Questions is a response from the LLM model to end the game of 20 questions
func (c *Client) End20Questions() {
	c.logger.Debug("ending 20 questions game")
}

// Play20Questions is a response from the LLM model to a game of 20 questions
func (c *Client) Play20Questions(ctx context.Context, msg types.TwitchMessage, messageID uuid.UUID) (string, error) {
	c.logger.Debug("play 20 questions called but not implemented for twitch", "messageID", messageID)
	return "", nil
}
