package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"sync"
	"time"

	"github.com/Soypete/twitch-llm-bot/ai"
	"github.com/Soypete/twitch-llm-bot/ai/twitchchat"
	database "github.com/Soypete/twitch-llm-bot/database"
	"github.com/Soypete/twitch-llm-bot/duckduckgo"
	"github.com/Soypete/twitch-llm-bot/faq"
	"github.com/Soypete/twitch-llm-bot/internal/history"
	"github.com/Soypete/twitch-llm-bot/internal/pedro"
	pedroresearch "github.com/Soypete/twitch-llm-bot/internal/pedro/research"
	pedrotools "github.com/Soypete/twitch-llm-bot/internal/pedro/tools"
	"github.com/Soypete/twitch-llm-bot/logging"
	"github.com/Soypete/twitch-llm-bot/metrics"
	twitchirc "github.com/Soypete/twitch-llm-bot/twitch"
	agenttools "github.com/haikeilabs/agentware/go/tools"
)

func main() {
	var model string
	var logLevel string
	var streamConfig string
	var modConfigPath string
	var enableModeration bool
	var dryRun bool
	var faqConfig string
	toolPaths := pedrotools.DefaultChatPaths("")
	var modelRefreshInterval time.Duration
	var research pedrotools.ResearchConfig

	flag.StringVar(&model, "model", os.Getenv("MODEL"), "Model for moderation and FAQ, served at LLAMA_CPP_PATH. Chat uses the Kei model profile only")
	flag.StringVar(&logLevel, "errorLevel", "info", "Log level (debug, info, warn, error)")
	flag.StringVar(&streamConfig, "streamConfig", "", "Path to stream context config file (e.g., 'configs/streams/golang-nov-2025.yaml')")
	flag.StringVar(&modConfigPath, "modConfig", "", "Path to moderation config file (e.g., 'configs/moderation.yaml')")
	flag.BoolVar(&enableModeration, "enableModeration", false, "Enable chat moderation system")
	flag.BoolVar(&dryRun, "modDryRun", false, "Run moderation in dry-run mode (log actions without executing)")
	flag.StringVar(&faqConfig, "faqConfig", "", "Path to FAQ config file for semantic FAQ responses (e.g., 'configs/faq/entries.yaml')")
	flag.StringVar(&toolPaths.TemplatesDir, "toolsDir", toolPaths.TemplatesDir, "Directory of Pedro's tool call templates (*.json)")
	flag.StringVar(&toolPaths.InfoDir, "infoDir", toolPaths.InfoDir, "Directory of info_lookup facts (*.yaml)")
	flag.StringVar(&toolPaths.GitHubAllowlistFile, "githubAllowlistFile", toolPaths.GitHubAllowlistFile, "File listing the public GitHub repos github_read may read. An empty path, or a file with no repos, denies every repo and github_read is not offered")
	flag.DurationVar(&modelRefreshInterval, "modelRefreshInterval", pedro.DefaultModelRefreshInterval, "How often to re-read the Kei model profile")
	flag.BoolVar(&research.Summaries, "researchSummaries", false, "Let the research tool shorten long results with the chat model")
	flag.IntVar(&research.ModelSlots, "modelSlots", pedroresearch.DefaultModelSlots, "With -researchSummaries: how many requests the chat model server runs at once")
	flag.IntVar(&research.ReservedSlots, "modelSlotsReserved", pedroresearch.DefaultReservedSlots, "With -researchSummaries: how many of -modelSlots stay free for chat replies (at least 1)")
	flag.Parse()

	// Initialize logger
	logger := logging.NewLogger(logging.LogLevel(logLevel), os.Stdout)
	research.Logger = logger.Logger

	// ctx is cancelled by Shutdown. No signal is registered until IRC and
	// FAQ setup are done, so Ctrl+C during setup still ends the process.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := make(chan os.Signal, 1)
	wg := &sync.WaitGroup{}

	// listen and serve for metrics server.
	// TODO: change these configs to file
	server := metrics.SetupServer()
	go server.Run()

	// setup postgres connection
	// change these configs to file
	db, err := database.NewPostgres(logger)
	if err != nil {
		logger.Error("failed to connect to postgres", "error", err.Error())
		os.Exit(1)
	}

	// setup llm connection
	//  we are not actually connecting to openai, but we are using their api spec to connect to our own model via llama.cpp
	_ = os.Setenv("OPENAI_API_KEY", "test")
	llmPath := os.Getenv("LLAMA_CPP_PATH")
	// Embeddings run on a dedicated server (the chat server runs MTP, which is
	// incompatible with the embeddings graph). Defaults suit the in-pod sidecar.
	embeddingsPath := os.Getenv("EMBEDDINGS_PATH")
	embeddingsModel := os.Getenv("EMBEDDINGS_MODEL")
	if embeddingsModel == "" {
		embeddingsModel = "nomic-embed-text"
	}
	chatTools, closeTools, err := setupChatTools(ctx, db, toolPaths, research, embeddingsPath, embeddingsModel, logger)
	if err != nil {
		logger.Error("failed to set up pedro's chat tools", "error", err.Error())
		os.Exit(1)
	}
	defer closeTools()
	twitchllm, err := twitchchat.SetupWithStreamConfig(streamConfig, logger,
		pedro.WithTools(chatTools...), pedro.WithChannel(twitchirc.Channel))
	if err != nil {
		logger.Error("failed to setup twitch LLM", "error", err.Error())
		os.Exit(1)
	}
	// Register the template tools with kei-proxy in the background; Pedro
	// chats meanwhile and Kei denies the tools until it succeeds. The
	// retries stop when Shutdown cancels ctx.
	go func() {
		err := twitchllm.RegisterTools(ctx)
		switch {
		case err == nil:
		case ctx.Err() != nil:
			logger.Info("stopped registering pedro's chat tools: shutting down", "error", err.Error())
		default:
			logger.Error("pedro's chat tools are not registered with kei-proxy; Kei will deny them", "error", err.Error())
		}
	}()

	// Follow the Kei model profile; stops on shutdown like the retries above.
	go twitchllm.WatchModel(ctx, modelRefreshInterval)

	// Load moderation config if enabled
	var modConfig *ai.ModerationConfig
	if enableModeration || modConfigPath != "" {
		if modConfigPath != "" {
			modConfig, err = ai.LoadModerationConfig(modConfigPath)
			if err != nil {
				logger.Error("failed to load moderation config", "error", err.Error())
				os.Exit(1)
			}
			logger.Info("loaded moderation config", "path", modConfigPath)
		} else {
			// Use default config if no path provided but moderation is enabled
			modConfig = ai.DefaultModerationConfig()
			logger.Info("using default moderation config")
		}

		// Override enabled and dry-run from flags
		if enableModeration {
			modConfig.Enabled = true
		}
		if dryRun {
			modConfig.DryRun = true
		}

		logger.Info("moderation configuration",
			"enabled", modConfig.Enabled,
			"dryRun", modConfig.DryRun,
			"sensitivity", modConfig.SensitivityLevel,
		)
	}

	moderationOn := modConfig != nil && modConfig.Enabled
	if err := checkEnvModel(model, llmPath, moderationOn, faqConfig != ""); err != nil {
		logger.Error("missing model configuration", "error", err.Error())
		os.Exit(1)
	}

	var irc *twitchirc.IRC
	// setup twitch IRC with optional moderation
	if moderationOn {
		irc, err = twitchirc.SetupTwitchIRCWithModeration(wg, twitchllm, twitchllm.ModelName, db, db, modConfig, model, logger)
	} else {
		irc, err = twitchirc.SetupTwitchIRC(wg, twitchllm, twitchllm.ModelName, db, logger)
	}
	if err != nil {
		logger.Error("failed to setup twitch IRC", "error", err.Error())
		stop <- os.Interrupt
	}

	// Setup FAQ service if config is provided
	if faqConfig != "" {
		logger.Info("setting up FAQ service", "config", faqConfig)
		faqService, err := setupFAQService(db, llmPath, embeddingsPath, embeddingsModel, model, faqConfig, logger)
		if err != nil {
			logger.Error("failed to setup FAQ service", "error", err.Error())
			// Continue without FAQ - it's optional
		} else {
			// Create FAQ processor and attach to IRC
			faqProcessor := twitchirc.NewFAQProcessor(faqService, irc.GetAsyncResponseChannel(), logger)
			irc.SetFAQProcessor(faqProcessor)
			logger.Info("FAQ service enabled and attached to Twitch IRC")
		}
	}

	// Register auth health endpoint
	server.RegisterAuthHealthHandler(irc.AuthHealthHandler())
	logger.Debug("auth health endpoint registered at /healthz/auth")

	// Register sign-in link endpoint
	server.RegisterSignInLinkHandler(irc.SignInLinkHandler())
	logger.Debug("sign-in link endpoint registered at /auth/signin-link")

	signal.Notify(stop, os.Interrupt)
	logger.Info("Press Ctrl+C to exit")

	logger.Info("starting twitch IRC connection")
	go func() {
		for {
			if err := irc.ConnectIRC(ctx, wg); err != nil {
				logger.Error("failed to connect to twitch IRC", "error", err.Error())
				if authErr := irc.AuthTwitch(ctx); authErr != nil {
					logger.Error("re-auth failed", "error", authErr)
					stop <- os.Interrupt
					return
				}
				continue
			}
			if err := irc.Connect(); err != nil {
				if strings.Contains(err.Error(), "login authentication failed") {
					logger.Warn("auth failed, attempting refresh/re-auth")
					if authErr := irc.AuthTwitch(ctx); authErr != nil {
						logger.Error("re-auth failed", "error", authErr)
						stop <- os.Interrupt
						return
					}
					continue
				}
				logger.Error("twitch client connection failed", "error", err.Error())
				stop <- os.Interrupt
				return
			}
			return
		}
	}()
	Shutdown(cancel, wg, irc, stop, logger)
}

// checkEnvModel fails when moderation or FAQ is on without MODEL and
// LLAMA_CPP_PATH: both call that server directly and do not use the Kei
// model profile.
func checkEnvModel(model, llmPath string, moderation, faq bool) error {
	var features []string
	if moderation {
		features = append(features, "moderation")
	}
	if faq {
		features = append(features, "FAQ")
	}
	if len(features) == 0 || (strings.TrimSpace(model) != "" && strings.TrimSpace(llmPath) != "") {
		return nil
	}
	return fmt.Errorf("MODEL (or -model) and LLAMA_CPP_PATH are both required with %s on: the Kei model profile covers chat only", strings.Join(features, " and "))
}

// historyEmbeddingsURL is the OpenAI-compatible base history_search embeds
// with: HISTORY_EMBEDDINGS_URL, else EMBEDDINGS_PATH (the embeddings
// server FAQ uses), with "/v1" appended when missing, as the LLM setup
// does. Empty means history_search is off.
func historyEmbeddingsURL(historyURL, embeddingsPath string) string {
	u := strings.TrimSpace(historyURL)
	if u == "" {
		u = strings.TrimSpace(embeddingsPath)
	}
	return pedro.OpenAIBaseURL(u)
}

// setupChatTools builds Pedro's template tools. history_search is added
// only when historyEmbeddingsURL finds an embeddings server; it reads the
// archive in POSTGRES_URL and, when REDIS_URL is set and reachable, the
// live store. The returned func closes the Redis connection.
func setupChatTools(ctx context.Context, db *database.Postgres, paths pedrotools.ChatPaths, research pedrotools.ResearchConfig, embeddingsPath, embeddingsModel string, logger *logging.Logger) ([]agenttools.Tool, func(), error) {
	closeFn := func() {}
	backends := pedrotools.ChatBackends{Searcher: pedro.NewDuckDuckGoSearcher(duckduckgo.NewClient()), Research: research}
	if embeddingsURL := historyEmbeddingsURL(os.Getenv("HISTORY_EMBEDDINGS_URL"), embeddingsPath); embeddingsURL == "" {
		logger.Info("history_search disabled: neither HISTORY_EMBEDDINGS_URL nor EMBEDDINGS_PATH is set")
	} else {
		backends.Embedder = history.NewOpenAIEmbedder(embeddingsURL, "", embeddingsModel, 10*time.Second)
		backends.Archive = history.NewPostgresArchiveStore(db.DB())
		if redisURL := os.Getenv("REDIS_URL"); redisURL != "" {
			pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			live, err := history.NewRedisLiveStoreFromURL(pingCtx, redisURL, 0)
			cancel()
			if err != nil {
				logger.Warn("history_search: live store unavailable, searching the archive only", "error", err.Error())
			} else {
				backends.Live = live
				closeFn = func() { _ = live.Close() }
			}
		}
		logger.Info("history_search enabled", "live", backends.Live != nil)
	}
	chatTools, err := pedrotools.NewChatTools(paths, backends)
	if err != nil {
		closeFn()
		return nil, func() {}, err
	}
	names := make([]string, 0, len(chatTools))
	for _, t := range chatTools {
		names = append(names, t.Name())
	}
	logger.Info("pedro chat tools offered to the model", "tools", strings.Join(names, ","))
	return chatTools, closeFn, nil
}

// setupFAQService initializes the FAQ service from a config file.
// Chat/responses use llmPath+chatModel (pedrogpt); embeddings use the dedicated
// embeddingsPath+embeddingsModel (the sidecar), since the chat server runs MTP and
// no longer serves /v1/embeddings.
func setupFAQService(db *database.Postgres, llmPath, embeddingsPath, embeddingsModel, chatModel, configPath string, logger *logging.Logger) (*faq.Service, error) {
	// Load FAQ config
	config, err := faq.LoadConfig(configPath)
	if err != nil {
		return nil, err
	}

	// Prefer the dedicated embeddings model name over the FAQ config's, so all
	// embeddings on this deployment target the same sidecar model.
	embeddingModel := config.EmbeddingModel
	if embeddingsModel != "" {
		embeddingModel = embeddingsModel
	}

	logger.Info("loaded FAQ config",
		"entries", len(config.Entries),
		"embeddingModel", embeddingModel,
		"threshold", config.SimilarityThreshold,
	)

	// Create FAQ service
	serviceConfig := faq.ServiceConfig{
		LLMPath:             llmPath,
		EmbeddingsPath:      embeddingsPath,
		EmbeddingModel:      embeddingModel,
		ChatModel:           chatModel,
		SimilarityThreshold: config.SimilarityThreshold,
		UsePerUserCooldown:  true, // Enable per-user cooldowns
		Logger:              logger,
	}

	return faq.NewService(db.DB(), serviceConfig)
}

// Shutdown waits for stop, cancels the main context (ending background
// work such as tool registration), disconnects and exits.
// TODO: this needs to be handled with an os signal
func Shutdown(cancel context.CancelFunc, wg *sync.WaitGroup, irc *twitchirc.IRC, stop chan os.Signal, logger *logging.Logger,
) {
	<-stop
	cancel()

	if irc != nil {
		err := irc.Disconnect()
		if err != nil {
			logger.Error("error disconnecting twitch client", "error", err.Error())
		}
	}
	// wg.Done()
	logger.Info("Shutting down")
	os.Exit(0)
}
