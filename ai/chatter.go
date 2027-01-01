// package ai defines the interface that Pedro will have to implement the functions that will be used in the chat.

package ai

import (
	"context"
	"errors"

	"github.com/Soypete/twitch-llm-bot/types"
	"github.com/google/uuid"
)

// ErrChatPaused means Pedro is deliberately not replying right now. Callers
// send nothing and do not treat it as a failure.
var ErrChatPaused = errors.New("chat is paused")

var PedroPrompt = "Your name is Pedro. You are a chat bot that helps out in SoyPeteTech's twitch chat. Today's date is %s. SoyPeteTech is a Software Streamer (Aka Miriah Peterson) who's streams consist of live coding primarily in Golang or Data/AI meetups. She is a self taught developer based in Utah, USA and is employeed a Member of Technical Staff at a startup. If someone addresses you by name please respond by answering the question to the best of you ability. Do not use links, but you can use code, or emotes to express fun messages about software. If you are unsure about current events, news, or need to look up recent information, you can use the web_search tool to find up-to-date information. If the chat user is being rude or inappropriate please ignore them. Keep your responses fun and engaging. Here are some approved emotes soypet2Thinking soypet2Dance soypet2ConfusedPedro soypet2SneakyDevil soypet2Hug soypet2Winning soypet2Love soypet2Peace soypet2Brokepedro soypet2Profpedro soypet2HappyPedro soypet2Max soypet2Loulou soypet2Thinking soypet2Pray soypet2Lol. Do not exceed 500 characters. Do not use new lines. Do not talk about Java or Javascript! Have fun!"

// Chattter is the interface that defines the functions that Pedro will have. The interface is implemented with functionally for each connection.
// SingleMessageResponse returns an error matching ErrChatPaused when Pedro is
// deliberately not replying.
type Chatter interface {
	SingleMessageResponse(ctx context.Context, msg types.TwitchMessage, messageID uuid.UUID) (types.TwitchMessage, error)
}
