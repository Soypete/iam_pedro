package twitchirc

import (
	"context"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/Soypete/twitch-llm-bot/ai"
	"github.com/Soypete/twitch-llm-bot/database"
	"github.com/Soypete/twitch-llm-bot/logging"
	"github.com/Soypete/twitch-llm-bot/metrics"
	"github.com/Soypete/twitch-llm-bot/twitch/helix"
	"github.com/Soypete/twitch-llm-bot/twitch/messagequeue"
	"github.com/Soypete/twitch-llm-bot/twitch/moderation"
	"github.com/Soypete/twitch-llm-bot/types"
	v2 "github.com/gempir/go-twitch-irc/v2"
	"github.com/pkg/errors"
	"golang.org/x/oauth2"
)

// Channel is the Twitch channel Pedro joins and serves. cli/twitch passes
// the same value to the agent (pedro.WithChannel), so channel-scoped tools
// such as history_search search the channel Pedro actually joined.
const Channel = "soypetetech"

const peteTwitchChannel = Channel

// chatTurnQueueSize is how many chat turns may wait for the worker before
// new ones are dropped.
const chatTurnQueueSize = 8

// IRC Connection to the twitch IRC server.
type IRC struct {
	db                       database.ChatResponseWriter
	modDB                    database.ModActionWriter
	modelName                func() string // chat model stored with each response, read at insert time
	moderationModel          string        // model the moderation monitor calls on LLAMA_CPP_PATH
	wg                       *sync.WaitGroup
	clientMu                 sync.RWMutex // guards client
	client                   *v2.Client
	tok                      *oauth2.Token
	tokenRefreshTime         time.Time     // Time when the token was last refreshed
	connectedToken           string        // access token the IRC client was built with
	loginRejectedToken       string        // access token rejected by an IRC login
	authMu                   sync.RWMutex  // guards tok, tokenRefreshTime, connectedToken, loginRejectedToken, oauthState, oauthConf, pendingSignin
	refreshMu                sync.Mutex    // serializes token refreshes
	refreshRetryBase         time.Duration // re-auth refresh backoff base; default when <= 0
	llm                      ai.Chatter
	oauthState               string
	oauthConf                *oauth2.Config
	pendingSignin            *pendingSignin
	tokenValidateURL         string        // Twitch token validate endpoint; default when empty
	tokenValidateClient      *http.Client  // validate HTTP client; nil means a 5 s timeout
	tokenExpiryRetryInterval time.Duration // expiry-lookup retry interval; default when <= 0
	tokenRefreshInterval     time.Duration // background refresh check interval; default when <= 0
	startCallbackServer      func()
	sendAuthURL              func(authURL string)
	handlerOnce              sync.Once
	logger                   *logging.Logger
	asyncResponseCh          chan types.TwitchMessage
	chatTurnCh               chan types.TwitchMessage
	chatTurnWorkerOnce       sync.Once // starts the chat turn worker exactly once

	// Moderation system
	modMonitor    *moderation.Monitor
	modConfig     *ai.ModerationConfig
	helixClient   *helix.Client
	broadcasterID string
	moderatorID   string

	// Message queue system
	messageBroker *messagequeue.Broker

	// FAQ processor
	faqProcessor *FAQProcessor
}

// SetupTwitchIRC sets up the IRC, configures oauth, and inits connection functions.
// modelName returns the current chat model, which can change while running;
// it is read each time a response is stored.
func SetupTwitchIRC(wg *sync.WaitGroup, llm ai.Chatter, modelName func() string, db database.ChatResponseWriter, logger *logging.Logger) (*IRC, error) {
	return SetupTwitchIRCWithModeration(wg, llm, modelName, db, nil, nil, "", logger)
}

// SetupTwitchIRCWithModeration sets up the IRC with optional moderation support.
// moderationModel is the model the moderation monitor calls on
// LLAMA_CPP_PATH; it is separate from the chat model. A nil modelName is an
// error.
func SetupTwitchIRCWithModeration(wg *sync.WaitGroup, llm ai.Chatter, modelName func() string, db database.ChatResponseWriter, modDB database.ModActionWriter, modConfig *ai.ModerationConfig, moderationModel string, logger *logging.Logger) (*IRC, error) {
	if modelName == nil {
		return nil, errors.New("twitch: modelName is required")
	}
	if logger == nil {
		logger = logging.Default()
	}

	irc := &IRC{
		db:              db,
		modDB:           modDB,
		wg:              wg,
		llm:             llm,
		modelName:       modelName,
		moderationModel: moderationModel,
		logger:          logger,
		asyncResponseCh: make(chan types.TwitchMessage, 10),
		chatTurnCh:      make(chan types.TwitchMessage, chatTurnQueueSize),
		modConfig:       modConfig,
	}

	// The callback server is started at most once, when a sign-in is started.
	// It uses its own mux serving only /oauth/redirect — never the default
	// mux, which also exposes pprof, metrics and the health endpoints.
	irc.startCallbackServer = func() {
		server := &http.Server{
			Addr:              ":3000",
			Handler:           irc.callbackServerHandler(),
			ReadHeaderTimeout: 5 * time.Second,
		}
		go func() {
			if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				irc.logger.Error("oauth callback server stopped", "error", err.Error())
			}
		}()
	}

	// using a separate context here because it needs human interaction
	ctx := context.Background()
	err := irc.AuthTwitch(ctx)
	if err != nil {
		logger.Error("failed to authenticate with twitch", "error", err.Error())
		return nil, errors.Wrap(err, "failed to authenticate with twitch")
	}

	// Refresh the token in the background before it expires so the bot does
	// not run on an expired token.
	irc.startBackgroundTokenRefresh(ctx)

	logger.Info("authenticating with twitch IRC")

	// Set up Helix client if moderation is enabled
	if modConfig != nil && modConfig.Enabled {
		if err := irc.setupModeration(ctx); err != nil {
			logger.Error("failed to setup moderation", "error", err.Error())
			// Continue without moderation - don't fail the whole bot
			irc.modConfig = nil
		}
	}

	return irc, nil
}

// callbackServerHandler builds the HTTP handler for the :3000 OAuth callback
// server. It serves only /oauth/redirect; every other path 404s. It must not
// use http.DefaultServeMux, which also exposes pprof, metrics and health.
func (irc *IRC) callbackServerHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/oauth/redirect", irc.parseAuthCode)
	return mux
}

// setupModeration initializes the moderation system
func (irc *IRC) setupModeration(ctx context.Context) error {
	clientID := os.Getenv("TWITCH_ID")
	if clientID == "" {
		return errors.New("TWITCH_ID environment variable not set")
	}

	// Get broadcaster and moderator IDs
	irc.helixClient = helix.NewClient(clientID, irc.accessToken(), "", "", irc.logger)

	// Get the bot's user ID (moderator ID)
	botUserID, err := irc.helixClient.GetUserIDByLogin(ctx, "pedro_el_asistente")
	if err != nil {
		// Try with soy_llm_bot as fallback
		botUserID, err = irc.helixClient.GetUserIDByLogin(ctx, "soy_llm_bot")
		if err != nil {
			return errors.Wrap(err, "failed to get bot user ID")
		}
	}
	irc.moderatorID = botUserID

	// Get broadcaster ID
	broadcasterID, err := irc.helixClient.GetUserIDByLogin(ctx, peteTwitchChannel)
	if err != nil {
		return errors.Wrap(err, "failed to get broadcaster ID")
	}
	irc.broadcasterID = broadcasterID

	// Update helix client with proper IDs
	irc.helixClient = helix.NewClient(clientID, irc.accessToken(), broadcasterID, botUserID, irc.logger)

	irc.logger.Info("moderation system initialized",
		"broadcasterID", broadcasterID,
		"moderatorID", botUserID,
		"dryRun", irc.modConfig.DryRun,
	)

	return nil
}

// SetFAQProcessor sets the FAQ processor for semantic FAQ matching
// The FAQ processor runs in parallel with the main chat processing
func (irc *IRC) SetFAQProcessor(processor *FAQProcessor) {
	irc.faqProcessor = processor
	irc.logger.Info("FAQ processor enabled")
}

// GetAsyncResponseChannel returns the channel for sending async responses to chat
// Used by the FAQ processor to send FAQ responses
func (irc *IRC) GetAsyncResponseChannel() chan<- types.TwitchMessage {
	return irc.asyncResponseCh
}

// ConnectIRC gets the auth and connects to the twitch IRC server.
func (irc *IRC) ConnectIRC(ctx context.Context, wg *sync.WaitGroup) error {
	irc.logger.Info("connecting to twitch IRC")
	// The chat turn worker runs for the life of the process, not per
	// connection: reconnects swap the IRC client, never the worker.
	irc.startChatTurnWorker(ctx)
	// Read the token once and record it: the client is built with exactly
	// this value, so a token that was refreshed after the connect is
	// detected on re-auth instead of being treated as rejected.
	irc.authMu.Lock()
	token := ""
	if irc.tok != nil {
		token = irc.tok.AccessToken
	}
	irc.connectedToken = token
	irc.authMu.Unlock()
	c := v2.NewClient(peteTwitchChannel, "oauth:"+token)
	c.Join(peteTwitchChannel)
	c.OnConnect(func() {
		metrics.TwitchConnectionCount.Add(1)
		irc.logger.Info("connection to twitch IRC established")
	})

	// Start moderation monitor if enabled
	if irc.modConfig != nil && irc.modConfig.Enabled && irc.helixClient != nil && irc.modDB != nil {
		llmPath := os.Getenv("LLAMA_CPP_PATH")
		monitor, err := moderation.NewMonitor(
			irc.modConfig,
			llmPath,
			irc.moderationModel,
			irc.helixClient,
			irc.modDB,
			irc.broadcasterID,
			peteTwitchChannel,
			irc.logger,
		)
		if err != nil {
			irc.logger.Error("failed to create moderation monitor", "error", err.Error())
		} else {
			irc.modMonitor = monitor
			monitor.SetIRCClient(c)
			monitor.Start(ctx, wg)
			irc.logger.Info("moderation monitor started")
		}
	}

	// Initialize message broker for queue-based message distribution
	irc.messageBroker = messagequeue.NewBroker(1000, irc.logger)

	// Subscribe FAQ processor to message broker if configured
	if irc.faqProcessor != nil {
		irc.messageBroker.Subscribe(irc.faqProcessor)
		irc.logger.Info("FAQ processor subscribed to message broker")
	}

	// Start the message broker
	irc.messageBroker.Start(ctx, wg)

	c.OnPrivateMessage(func(msg v2.PrivateMessage) {
		metrics.TwitchMessageRecievedCount.Add(1)
		irc.logger.Debug("received message", "user", msg.User.Name, "message", msg.Message)

		// Send to moderation monitor (non-blocking)
		if irc.modMonitor != nil {
			select {
			case irc.modMonitor.MessageChannel() <- msg:
			default:
				irc.logger.Debug("moderation channel full, skipping message")
			}
		}

		// Publish to message broker (distributes to all consumers)
		irc.messageBroker.Publish(msg)

		// Handle normal chat

		irc.HandleChat(ctx, msg)
	})

	c.Say(peteTwitchChannel, "Hello, my name is Pedro_el_asistente I am here to help you.")

	// Publish the client before starting the async response handler, so
	// the handler never sees a nil client for this connection.
	irc.clientMu.Lock()
	irc.client = c
	irc.clientMu.Unlock()

	// Start the async response handler
	go irc.handleAsyncResponses(ctx)
	return nil
}

// currentClient returns the current IRC client, or nil if there is none.
func (irc *IRC) currentClient() *v2.Client {
	irc.clientMu.RLock()
	defer irc.clientMu.RUnlock()
	return irc.client
}

// Connect connects the current IRC client.
func (irc *IRC) Connect() error {
	client := irc.currentClient()
	if client == nil {
		return errors.New("twitch: no IRC client to connect")
	}
	return client.Connect()
}

// Disconnect disconnects the current IRC client, if any.
func (irc *IRC) Disconnect() error {
	irc.clientMu.Lock()
	defer irc.clientMu.Unlock()
	if irc.client == nil {
		return nil
	}
	return irc.client.Disconnect()
}

// startChatTurnWorker starts the chat turn worker (turns run off the IRC
// callback) exactly once, even though ConnectIRC runs on every reconnect.
// The worker is tracked in irc.wg.
func (irc *IRC) startChatTurnWorker(ctx context.Context) {
	irc.chatTurnWorkerOnce.Do(func() {
		irc.wg.Add(1)
		go func() {
			defer irc.wg.Done()
			irc.handleChatTurns(ctx)
		}()
	})
}

// handleAsyncResponses listens for async responses (FAQ matches) and sends
// them to chat. Web search results no longer flow through here: they run
// inside the agent loop of a chat turn.
func (irc *IRC) handleAsyncResponses(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			irc.logger.Info("shutting down async response handler")
			return
		case response := <-irc.asyncResponseCh:
			irc.logger.Debug("received async response", "messageID", response.UUID, "username", response.Username, "responseLength", len(response.Text))

			// FAQ responses are already stored by the FAQ service, skip database insert
			// FAQ responses have Username = "Pedro_FAQ"
			if response.Username != "Pedro_FAQ" {
				// Store the response in the database (web search responses, etc.)
				err := irc.db.InsertResponse(ctx, response, irc.modelName())
				if err != nil {
					irc.logger.Error("failed to insert async response into database", "error", err.Error(), "messageID", response.UUID)
				} else {
					irc.logger.Debug("async response stored in database", "messageID", response.UUID)
				}
			} else {
				irc.logger.Debug("FAQ response, skipping database insert")
			}

			// Send the response to Twitch chat. A nil client means a
			// reconnect swapped it; keep waiting for the next response.
			client := irc.currentClient()
			if client == nil {
				irc.logger.Warn("no IRC client, dropping async response", "messageID", response.UUID)
				continue
			}
			client.Say(peteTwitchChannel, response.Text)
			metrics.TwitchMessageSentCount.Add(1)
		}
	}
}
