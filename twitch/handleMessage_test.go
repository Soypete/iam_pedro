package twitchirc

import (
	"context"
	"reflect"
	"testing"

	"github.com/Soypete/twitch-llm-bot/logging"
	types "github.com/Soypete/twitch-llm-bot/types"
	v2 "github.com/gempir/go-twitch-irc/v2"
	"github.com/google/uuid"
)

func Test_cleanMessage(t *testing.T) {
	tests := []struct {
		name string
		msg  v2.PrivateMessage
		want types.TwitchMessage
	}{
		{
			name: "Restream+Youtube",
			msg: v2.PrivateMessage{
				User: v2.User{
					DisplayName: "[RestreamBot]",
				},
				Message: "[YouTube: IMJONEZZ] Yeah, conversation history, is that what you're wondering about?",
			},
			want: types.TwitchMessage{
				Username: "IMJONEZZ",
				Text:     "Yeah, conversation history, is that what you're wondering about?",
			},
		},
		{
			name: "Restream+Youtube",
			msg: v2.PrivateMessage{
				User: v2.User{
					DisplayName: "[RestreamBot]",
				},
				Message: "[YouTube: MD Habib] Also i have to make a chatbot",
			},
			want: types.TwitchMessage{
				Username: "MD Habib",
				Text:     "Also i have to make a chatbot",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := cleanMessage(tt.msg); !reflect.DeepEqual(got.Username, tt.want.Username) && !reflect.DeepEqual(got.Text, tt.want.Text) {
				t.Errorf("cleanMessage() = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_needsResponseChat(t *testing.T) {
	tests := []struct {
		name string
		msg  types.TwitchMessage
		want bool
	}{
		{
			name: "Pedro",
			msg: types.TwitchMessage{
				Text: "hey, Pedro tell me a joke",
			},
			want: true,
		},
		{
			name: "llm",
			msg: types.TwitchMessage{
				Text: "hey, llm tell me a joke",
			},
			want: true,
		},
		{
			name: "bot",
			msg: types.TwitchMessage{
				Text: "hey, bot tell me a joke",
			},
			want: true,
		},
		{
			name: "no response",
			msg: types.TwitchMessage{
				Text: "hey, tell me a joke",
			},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := needsResponseChat(tt.msg); got != tt.want {
				t.Errorf("needsResponseChat() = %v, want %v", got, tt.want)
			}
		})
	}
}

type fakeChatter struct {
	calls int
}

func (f *fakeChatter) SingleMessageResponse(ctx context.Context, msg types.TwitchMessage, messageID uuid.UUID) (types.TwitchMessage, error) {
	f.calls++
	return types.TwitchMessage{
		Username: "Pedro",
		Text:     "hi",
	}, nil
}

type fakeChatResponseWriter struct {
	insertMessageCalls  int
	insertResponseCalls int
}

func (f *fakeChatResponseWriter) InsertMessage(ctx context.Context, msg types.TwitchMessage) (uuid.UUID, error) {
	f.insertMessageCalls++
	return uuid.New(), nil
}

func (f *fakeChatResponseWriter) InsertResponse(ctx context.Context, resp types.TwitchMessage, modelName string) error {
	f.insertResponseCalls++
	return nil
}

func TestHandleChat_RepliesOnlyWhenMentioned(t *testing.T) {
	tests := []struct {
		name           string
		displayName    string
		message        string
		wantLLMCalls   int
		wantInsertMsg  int
		wantInsertResp int
	}{
		{
			name:           "capitalized mention",
			displayName:    "viewer",
			message:        "hey Pedro, what is Go?",
			wantLLMCalls:   1,
			wantInsertMsg:  1,
			wantInsertResp: 1,
		},
		{
			name:           "lowercase mention",
			displayName:    "viewer",
			message:        "hey pedro",
			wantLLMCalls:   1,
			wantInsertMsg:  1,
			wantInsertResp: 1,
		},
		{
			name:        "no mention",
			displayName: "viewer",
			message:     "nice stream today",
		},
		{
			name:        "nightbot ignored",
			displayName: "Nightbot",
			message:     "Pedro is here",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeDB := &fakeChatResponseWriter{}
			fakeLLM := &fakeChatter{}
			irc := &IRC{
				db:              fakeDB,
				llm:             fakeLLM,
				modelName:       "test",
				logger:          logging.Default(),
				asyncResponseCh: make(chan types.TwitchMessage, 1),
				Client:          v2.NewClient("test", "oauth:test"),
			}

			irc.HandleChat(context.Background(), v2.PrivateMessage{
				User:    v2.User{DisplayName: tt.displayName},
				Message: tt.message,
			})

			if got := fakeLLM.calls; got != tt.wantLLMCalls {
				t.Errorf("SingleMessageResponse calls = %d, want %d", got, tt.wantLLMCalls)
			}
			if got := fakeDB.insertMessageCalls; got != tt.wantInsertMsg {
				t.Errorf("InsertMessage calls = %d, want %d", got, tt.wantInsertMsg)
			}
			if got := fakeDB.insertResponseCalls; got != tt.wantInsertResp {
				t.Errorf("InsertResponse calls = %d, want %d", got, tt.wantInsertResp)
			}
		})
	}
}
