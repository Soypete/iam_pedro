package metrics

import (
	"expvar"
	"net/http"
	_ "net/http/pprof"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

var (
	// Expvar metrics (legacy)
	EmptyLLMResponseCount      = expvar.NewInt("empty_llm_response_count")
	SuccessfulLLMGenCount      = expvar.NewInt("successful_llm_gen_count")
	FailedLLMGenCount          = expvar.NewInt("failed_llm_gen_count")
	TwitchConnectionCount      = expvar.NewInt("twitch_connection_count")
	TwitchMessageRecievedCount = expvar.NewInt("twitch_message_recieved_count")
	TwitchMessageSentCount     = expvar.NewInt("twitch_message_sent_count")
	TwitchChatTurnDroppedCount = expvar.NewInt("twitch_chat_turn_dropped_count")
	TwitchChatTurnApologyCount = expvar.NewInt("twitch_chat_turn_apology_count")
	WebSearchSuccessCount      = expvar.NewInt("web_search_success_count")
	WebSearchFailCount         = expvar.NewInt("web_search_fail_count")
	FAQCheckCount              = expvar.NewInt("faq_check_count")
	FAQMatchCount              = expvar.NewInt("faq_match_count")
	FAQResponseSentCount       = expvar.NewInt("faq_response_sent_count")
	FAQCheckFailCount          = expvar.NewInt("faq_check_fail_count")
	// Tool manifest registration with kei-proxy, one count per attempt.
	ToolRegistrationSuccessCount = expvar.NewInt("tool_registration_success_count")
	ToolRegistrationFailCount    = expvar.NewInt("tool_registration_fail_count")
	// Kei model profile: successful and failed reads (startup and
	// re-reads), model changes while running, and a gauge that is 1 while
	// chat is paused because no profile is active.
	ModelProfileRefreshCount     = expvar.NewInt("model_profile_refresh_count")
	ModelProfileRefreshFailCount = expvar.NewInt("model_profile_refresh_fail_count")
	ModelSwapCount               = expvar.NewInt("model_swap_count")
	ChatPausedNoActiveProfile    = expvar.NewInt("chat_paused_no_active_profile")

	// Moderation metrics (expvar)
	ModActionTotal    = expvar.NewInt("mod_action_total")
	ModActionSuccess  = expvar.NewInt("mod_action_success")
	ModActionFailed   = expvar.NewInt("mod_action_failed")
	ModActionNoAction = expvar.NewInt("mod_action_no_action")

	// Prometheus metrics with labels
	// Moderation Prometheus metrics
	ModerationActionsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "moderation_actions_total",
			Help: "Total number of moderation actions by tool type",
		},
		[]string{"tool", "success"},
	)

	ModerationEvaluationsTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "moderation_evaluations_total",
			Help: "Total number of messages evaluated for moderation",
		},
	)

	ModerationDecisionDuration = prometheus.NewHistogram(
		prometheus.HistogramOpts{
			Name:    "moderation_decision_duration_seconds",
			Help:    "Duration of moderation decision-making process",
			Buckets: prometheus.DefBuckets,
		},
	)

	// Research (subagent fan-out) Prometheus metrics
	ResearchFanoutSources = prometheus.NewHistogram(
		prometheus.HistogramOpts{
			Name:    "research_fanout_sources",
			Help:    "Number of sources one research call asked at the same time",
			Buckets: prometheus.LinearBuckets(1, 1, 5),
		},
	)

	ResearchSourceDuration = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "research_source_duration_seconds",
			Help:    "Time a research source took, including its Kei authorization",
			Buckets: prometheus.DefBuckets,
		},
		[]string{"source"},
	)

	ResearchSourceCallsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "research_source_calls_total",
			Help: "Research source calls by outcome: ok, denied, timeout, canceled or failed",
		},
		[]string{"source", "outcome"},
	)
)

type Server struct {
	*http.Server
}

func SetupServer() *Server {

	// pprof is setup by importing the net/http/pprof package
	server := &http.Server{
		Addr:         ":6060",
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 10 * time.Second,
	}

	// setup expvar cache
	EmptyLLMResponseCount.Set(0)
	SuccessfulLLMGenCount.Set(0)
	FailedLLMGenCount.Set(0)
	TwitchConnectionCount.Set(0)
	TwitchMessageRecievedCount.Set(0)
	TwitchMessageSentCount.Set(0)
	TwitchChatTurnDroppedCount.Set(0)
	TwitchChatTurnApologyCount.Set(0)
	WebSearchSuccessCount.Set(0)
	WebSearchFailCount.Set(0)
	ModActionTotal.Set(0)
	ModActionSuccess.Set(0)
	ModActionFailed.Set(0)
	ModActionNoAction.Set(0)
	FAQCheckCount.Set(0)
	FAQMatchCount.Set(0)
	FAQResponseSentCount.Set(0)
	FAQCheckFailCount.Set(0)
	ToolRegistrationSuccessCount.Set(0)
	ToolRegistrationFailCount.Set(0)
	ModelProfileRefreshCount.Set(0)
	ModelProfileRefreshFailCount.Set(0)
	ChatPausedNoActiveProfile.Set(0)
	ModelSwapCount.Set(0)

	reg := prometheus.NewRegistry()
	reg.MustRegister(
		collectors.NewBuildInfoCollector(),
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		collectors.NewExpvarCollector(
			map[string]*prometheus.Desc{
				"twitch_connection_count":          prometheus.NewDesc("twitch_connection_count", "number of times twitch connection was established", nil, nil),
				"twitch_message_recieved_count":    prometheus.NewDesc("twitch_message_recieved_count", "number of times twitch recieved a message", nil, nil),
				"twitch_message_sent_count":        prometheus.NewDesc("twitch_message_sent_count", "number of times twitch sent a message", nil, nil),
				"twitch_chat_turn_dropped_count":   prometheus.NewDesc("twitch_chat_turn_dropped_count", "number of chat turns dropped because the turn queue was full", nil, nil),
				"twitch_chat_turn_apology_count":   prometheus.NewDesc("twitch_chat_turn_apology_count", "number of chat turns that ended in an apology to the viewer", nil, nil),
				"empty_llm_response_count":         prometheus.NewDesc("empty_llm_response_count", "number of times llm responded with and empty string ", nil, nil),
				"successful_llm_gen_count":         prometheus.NewDesc("successful_llm_gen_count", "number of times llm generated a valid response", nil, nil),
				"failed_llm_gen_count":             prometheus.NewDesc("failed_llm_gen_count", "number of times errors occured in llm generation", nil, nil),
				"web_search_success_count":         prometheus.NewDesc("web_search_success_count", "number of successful web searches", nil, nil),
				"web_search_fail_count":            prometheus.NewDesc("web_search_fail_count", "number of failed web searches", nil, nil),
				"mod_action_total":                 prometheus.NewDesc("mod_action_total", "total number of moderation actions", nil, nil),
				"mod_action_success":               prometheus.NewDesc("mod_action_success", "number of successful moderation actions", nil, nil),
				"mod_action_failed":                prometheus.NewDesc("mod_action_failed", "number of failed moderation actions", nil, nil),
				"mod_action_no_action":             prometheus.NewDesc("mod_action_no_action", "number of no-action moderation decisions", nil, nil),
				"faq_check_count":                  prometheus.NewDesc("faq_check_count", "number of FAQ checks performed", nil, nil),
				"faq_match_count":                  prometheus.NewDesc("faq_match_count", "number of FAQ matches found", nil, nil),
				"faq_response_sent_count":          prometheus.NewDesc("faq_response_sent_count", "number of FAQ responses sent", nil, nil),
				"faq_check_fail_count":             prometheus.NewDesc("faq_check_fail_count", "number of FAQ check failures", nil, nil),
				"tool_registration_success_count":  prometheus.NewDesc("tool_registration_success_count", "number of tool manifest registrations kei-proxy accepted", nil, nil),
				"tool_registration_fail_count":     prometheus.NewDesc("tool_registration_fail_count", "number of failed tool manifest registration attempts", nil, nil),
				"model_profile_refresh_count":      prometheus.NewDesc("model_profile_refresh_count", "number of kei model profile reads that returned an active profile, including the one at startup", nil, nil),
				"model_profile_refresh_fail_count": prometheus.NewDesc("model_profile_refresh_fail_count", "number of failed kei model profile reads, including those at startup: kei-proxy unreachable or the profile incomplete. An unassigned or inactive profile is not a failed read", nil, nil),
				"model_swap_count":                 prometheus.NewDesc("model_swap_count", "number of times the chat model changed while running", nil, nil),
				"chat_paused_no_active_profile":    prometheus.NewDesc("chat_paused_no_active_profile", "1 while chat is paused because no kei model profile is active, else 0", nil, nil),
			},
		),
		// Register moderation metrics
		ModerationActionsTotal,
		ModerationEvaluationsTotal,
		ModerationDecisionDuration,
		// Register research metrics
		ResearchFanoutSources,
		ResearchSourceDuration,
		ResearchSourceCallsTotal,
	)

	http.Handle("/metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
	http.HandleFunc("/healthz", healthzHandler)
	return &Server{server}
}

// RegisterAuthHealthHandler registers the auth health check endpoint
func (s *Server) RegisterAuthHealthHandler(handler http.HandlerFunc) {
	http.HandleFunc("/healthz/auth", handler)
}

// RegisterSignInLinkHandler registers the sign-in link endpoint. The ingress
// exposes /healthz* to the tailnet, so this path must stay outside that prefix.
func (s *Server) RegisterSignInLinkHandler(handler http.HandlerFunc) {
	http.HandleFunc("/auth/signin-link", handler)
}

// healthzHandler returns a simple health check response
func healthzHandler(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("OK"))
}

func (s *Server) Run() {
	_ = s.ListenAndServe()
}
