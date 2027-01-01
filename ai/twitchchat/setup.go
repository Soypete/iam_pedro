// package twitchchat is the implemtation of the chatter interface for twitch chat.
package twitchchat

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/Soypete/twitch-llm-bot/ai"
	"github.com/Soypete/twitch-llm-bot/internal/pedro"
	"github.com/Soypete/twitch-llm-bot/logging"
	"github.com/haikeilabs/agentware/go/llm"
)

// Client is a client for interacting with Pedro's agent and the database.
type Client struct {
	agent          *pedro.Agent
	chatHistory    []llm.Message
	historyMu      sync.Mutex // guards chatHistory
	logger         *logging.Logger
	streamConfig   string
	streamAddendum string
}

// Setup creates a new twitch chat bot. See SetupWithStreamConfig for opts.
func Setup(llmPath string, modelName string, logger *logging.Logger, opts ...pedro.Option) (*Client, error) {
	return SetupWithStreamConfig(llmPath, modelName, "", logger, opts...)
}

// SetupWithStreamConfig creates a new twitch chat bot with optional stream
// context configuration. The caller owns the tool set: pass it with
// pedro.WithTools (cli/twitch passes the template tools from
// configs/tools). Without WithTools the agent runs with no tools.
//
// llmPath and modelName are the fallback: when a kei-proxy runtime socket is
// configured (KEI_RUNTIME_SOCKET_PATH), the model and endpoint come from the
// agent's Kei model profile.
func SetupWithStreamConfig(llmPath string, modelName string, streamConfigPath string, logger *logging.Logger, opts ...pedro.Option) (*Client, error) {
	if logger == nil {
		logger = logging.Default()
	}

	logger.Info("setting up twitch chat LLM client", "path", pedro.LoggableEndpoint(llmPath), "streamConfig", streamConfigPath)

	// Kei configuration: the agent resolves Pedro's service principal from
	// KEI_SERVICE_PRINCIPAL_NAME and uses it for both the kei-proxy socket
	// session (KEI_RUNTIME_SOCKET_PATH, which a service principal
	// requires) and the default policy/audit subject. Without a socket the
	// deprecated kei-proxy subprocess is used; when kei-proxy is
	// unreachable at request time, tool calls are denied and Pedro still
	// answers chat. The viewer is never the caller.
	agent, err := pedro.New(pedro.Config{
		ModelEndpoint: pedro.OpenAIBaseURL(llmPath),
		ModelName:     modelName,
		Source:        "twitch",
		// Twitch chat answers must stay fast: one tool round (a web
		// search) plus the final reply, then stop.
		MaxIterations: 2,
		Logger:        logger.Logger,
	}, opts...)
	if err != nil {
		logger.Error("failed to create pedro agent", "error", err.Error())
		return nil, fmt.Errorf("failed to create pedro agent: %w", err)
	}

	client := &Client{
		agent:        agent,
		logger:       logger,
		streamConfig: streamConfigPath,
	}

	// Load stream config if path provided
	if streamConfigPath != "" {
		logger.Info("loading stream configuration", "path", streamConfigPath)
		config, err := ai.LoadStreamConfig(streamConfigPath)
		if err != nil {
			logger.Error("failed to load stream config", "error", err.Error(), "path", streamConfigPath)
			return nil, fmt.Errorf("failed to load stream config from '%s': %w", streamConfigPath, err)
		}

		client.streamAddendum = ai.GenerateMeetupAddendum(config)
		logger.Info("stream context enabled", "eventTitle", config.EventInfo.Title)
	}

	return client, nil
}

// RegisterTools registers the agent's template tools with kei-proxy,
// retrying with backoff until it succeeds or ctx is done (see
// pedro.Agent.RegisterTools). Kei denies those tools until it succeeds.
func (c *Client) RegisterTools(ctx context.Context) error {
	return c.agent.RegisterTools(ctx)
}

// WatchModel keeps the model in step with the Kei model profile until ctx is
// done (see pedro.Agent.WatchModel).
func (c *Client) WatchModel(ctx context.Context, interval time.Duration) {
	c.agent.WatchModel(ctx, interval)
}

// ModelName is the model the next chat turn will use.
func (c *Client) ModelName() string {
	return c.agent.ModelName()
}

// SetupWithMeetupMode is deprecated - use SetupWithStreamConfig instead
// Kept for backward compatibility
func SetupWithMeetupMode(llmPath string, modelName string, meetupSlug string, logger *logging.Logger, opts ...pedro.Option) (*Client, error) {
	if meetupSlug == "" {
		return SetupWithStreamConfig(llmPath, modelName, "", logger, opts...)
	}
	// Convert slug to path for backward compatibility
	configPath := fmt.Sprintf("configs/streams/%s.yaml", meetupSlug)
	return SetupWithStreamConfig(llmPath, modelName, configPath, logger, opts...)
}
