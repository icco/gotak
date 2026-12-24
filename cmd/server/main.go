// Package main implements the gotak HTTP server, providing the REST API,
// authentication, persistence, and AI endpoints for the Tak game.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"html/template"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"
	"github.com/microcosm-cc/bluemonday"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	httpSwagger "github.com/swaggo/http-swagger/v2"
	"github.com/unrolled/render"
	"github.com/unrolled/secure"
	"go.icco.me/gotak"
	"go.icco.me/gotak/ai"
	"go.icco.me/gotak/cmd/server/docs"
	"go.icco.me/gutil/logging"
	"go.icco.me/gutil/tracing"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	otelprom "go.opentelemetry.io/otel/exporters/prometheus"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	semconv "go.opentelemetry.io/otel/semconv/v1.40.0"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

var (
	// Renderer is a renderer for all occasions. These are our preferred default options.
	// See:
	//  - https://github.com/unrolled/render/blob/v1/README.md
	//  - https://godoc.org/gopkg.in/unrolled/render.v1
	Renderer = render.New(render.Options{
		Charset:                   "UTF-8",
		Directory:                 "views",
		DisableHTTPErrorRendering: false,
		Extensions:                []string{".tmpl", ".html"},
		IndentJSON:                false,
		IndentXML:                 true,
		Layout:                    "layout",
		RequirePartials:           true,
		Funcs:                     []template.FuncMap{},
	})

	log       = logging.Must(logging.NewLogger(gotak.Service))
	ugcPolicy = bluemonday.StrictPolicy()

	llmEngine ai.Engine
)

// @title GoTak API
// @version 1.0
// @description A Tak game server API with authentication
// @contact.name API Support
// @contact.url http://github.com/icco/gotak
// @license.name MIT
// @license.url https://github.com/icco/gotak/blob/main/LICENSE
// @BasePath /
// @securityDefinitions.apikey BearerAuth
// @in header
// @name Authorization
// @description JWT token in format: Bearer {token}

// serverName is the otelhttp span/metric scope.
const serverName = "gotak"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	shutdownTracing, err := tracing.Init(ctx, gotak.Service)
	if err != nil {
		log.Panicw("failed to initialize tracing", zap.Error(err))
		return
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := shutdownTracing(shutdownCtx); err != nil {
			log.Warnw("failed to shutdown tracing", zap.Error(err))
		}
	}()

	port := "8080"
	if fromEnv := os.Getenv("PORT"); fromEnv != "" {
		port = fromEnv
	}
	log.Infow("Starting up", "host", "https://gotak.app")

	isDev := os.Getenv("NAT_ENV") != "production"

	registry := prometheus.NewRegistry()
	exporter, err := otelprom.New(otelprom.WithRegisterer(registry))
	if err != nil {
		log.Panicw("otel prometheus exporter", zap.Error(err))
		return
	}
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(exporter))
	otel.SetMeterProvider(mp)
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := mp.Shutdown(shutdownCtx); err != nil {
			log.Warnw("meter provider shutdown", zap.Error(err))
		}
	}()

	db, err := getDB()
	if err != nil {
		log.Panicw("could not get db", zap.Error(err))
		return
	}
	defer func() {
		sqlDB, err := db.DB()
		if err == nil {
			if cerr := sqlDB.Close(); cerr != nil {
				log.Warnw("failed to close db", zap.Error(cerr))
			}
		}
	}()

	engine, err := ai.NewLLMEngineFromEnv(ctx)
	if err != nil {
		log.Panicw("failed to initialize LLM engine", zap.Error(err))
		return
	}
	if engine != nil {
		llmEngine = engine
		log.Infow("LLM AI opponent initialized")
	}

	metricsHandler := promhttp.HandlerFor(registry, promhttp.HandlerOpts{})
	handler := buildRouter(routerOptions{
		IsDev:          isDev,
		MetricsHandler: metricsHandler,
		DB:             db,
	})

	server := &http.Server{
		Addr:              ":" + port,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20, // 1MB
	}

	go func() {
		log.Infow("http server starting", "addr", server.Addr)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Errorw("http server", zap.Error(err))
			stop()
		}
	}()

	<-ctx.Done()
	log.Info("shutting down")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		log.Errorw("http shutdown", zap.Error(err))
	}
}

// routerOptions configures buildRouter.
type routerOptions struct {
	IsDev          bool
	MetricsHandler http.Handler
	DB             *gorm.DB
	HubManager     *spectateHubManager
}

// buildRouter wires the chi router with logging, CORS, security headers,
// /metrics, and otelhttp instrumentation (excluding /metrics).
func buildRouter(opts routerOptions) http.Handler {
	swaggerHandler := httpSwagger.Handler(
		httpSwagger.URL(swaggerDocURL),
	)
	swaggerPolicy, err := swaggerCSP(swaggerHandler)
	if err != nil {
		log.Panicw("failed to build swagger csp", zap.Error(err))
	}

	r := chi.NewRouter()
	r.Use(middleware.ClientIPFromXFF(trustedProxies...))
	r.Use(logging.Middleware(log.Desugar()))
	r.Use(routeTag)
	r.Use(recoverPanics)

	r.Use(cors.New(cors.Options{
		AllowCredentials:   true,
		OptionsPassthrough: true,
		AllowedOrigins:     []string{"*"},
		AllowedMethods:     []string{"GET", "POST", "OPTIONS"},
		AllowedHeaders:     []string{"Accept", "Authorization", "Content-Type", "X-CSRF-Token"},
		ExposedHeaders:     []string{"Link"},
		MaxAge:             300, // Maximum value not ignored by any of major browsers
	}).Handler)

	r.NotFound(notFoundHandler)

	if opts.MetricsHandler != nil {
		r.Method(http.MethodGet, "/metrics", opts.MetricsHandler)
	}

	r.Group(func(r chi.Router) {
		r.Use(secure.New(secure.Options{
			BrowserXssFilter:      true,
			ContentSecurityPolicy: csp,
			ContentTypeNosniff:    true,
			FrameDeny:             true,
			HostsProxyHeaders:     []string{"X-Forwarded-Host"},
			IsDevelopment:         opts.IsDev,
			SSLProxyHeaders:       map[string]string{"X-Forwarded-Proto": "https"},
			SSLRedirect:           !opts.IsDev,
			STSIncludeSubdomains:  true,
			STSPreload:            true,
			STSSeconds:            315360000,
		}).Handler)

		r.Get("/", rootHandler)
		r.Get("/healthz", healthCheckHandler)
		r.Get("/.well-known/assetlinks.json", assetLinksHandler)
		r.With(secure.New(secure.Options{ContentSecurityPolicy: swaggerPolicy}).Handler).Get("/swagger/*", swaggerHandler)

		r.Mount("/auth", AuthRoutes())

		r.Get("/game/{slug}", getGameHandler)
		r.Get("/game/{slug}/replay", getReplayHandler)
		r.Get("/game/{slug}/ptn", getPTNHandler)
		r.Get("/game/{slug}/position/{turn}", getPositionHandler)
		r.Get("/game/{slug}/{turn}", getTurnHandler)
		if opts.DB != nil || opts.HubManager != nil {
			r.Get("/game/{slug}/spectate", func(w http.ResponseWriter, r *http.Request) {
				spectateHandlerWithDB(w, r, opts.DB, opts.HubManager)
			})
		} else {
			r.Get("/game/{slug}/spectate", spectateHandler)
		}
		if opts.DB != nil {
			r.Get("/game/{slug}/chat", func(w http.ResponseWriter, r *http.Request) {
				getGameChatHandlerWithDB(w, r, opts.DB)
			})
		} else {
			r.Get("/game/{slug}/chat", getGameChatHandler)
		}

		r.Group(func(r chi.Router) {
			r.Use(limitByClientIP(engineRequestsPerMinute, time.Minute))
			r.Post("/analyze/game/{slug}", postAnalyzeHandler)
			r.Post("/analyze/position", postAnalyzePositionHandler)
			r.Post("/analyze/compare-moves", postCompareMovesHandler)
			r.Post("/analyze/tree", postAnalyzeTreeHandler)
		})
		r.Group(func(r chi.Router) {
			r.Use(limitByClientIP(readRequestsPerMinute, time.Minute))
			r.Get("/analyze/game/{slug}/report", getAnalyzeReportHandler)
			r.Get("/analyze/openings", getOpeningsHandler)
			r.Get("/analyze/heatmap", getHeatmapHandler)
			r.Get("/analyze/game/{slug}/jobs/{id}", getAnalyzeJobHandler)
		})
		r.Get("/puzzles/tactical", getTacticalPuzzleHandler)
		r.Post("/puzzles/{id}/attempt", postPuzzleAttemptHandler)

		r.Group(func(r chi.Router) {
			r.Use(authMiddleware)
			r.Get("/game/new", newGameHandler)
			r.Post("/game/new", newGameHandler)
			r.Post("/game/{slug}/join", joinGameHandler)
			r.Post("/game/{slug}/move", newMoveHandler)
			r.Post("/game/{slug}/annotate", annotateHandler)
			r.Post("/game/{slug}/ai-move", PostAIMoveHandler)
			r.With(limitByClientIP(engineRequestsPerMinute, time.Minute)).Post("/puzzles/mine/{slug}", postMinePuzzlesHandler)
		})
	})

	return otelhttp.NewHandler(r, serverName,
		otelhttp.WithFilter(func(req *http.Request) bool {
			return req.URL.Path != "/metrics"
		}),
	)
}

// routeTag stamps the chi route pattern onto otelhttp metric labels.
func routeTag(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r)
		labeler, ok := otelhttp.LabelerFromContext(r.Context())
		if !ok {
			return
		}
		if pattern := chi.RouteContext(r.Context()).RoutePattern(); pattern != "" {
			labeler.Add(semconv.HTTPRoute(pattern))
		}
	})
}

// @Summary Get API information
// @Description Returns basic API information and available endpoints
// @Tags info
// @Accept json
// @Produce html
// @Success 200 {string} string "HTML page with API information"
// @Router / [get]
func rootHandler(w http.ResponseWriter, r *http.Request) {
	l := logging.FromContext(r.Context())
	spec, err := docs.GetSwaggerSpec()
	if err != nil {
		l.Errorw("failed to parse swagger.json", zap.Error(err))
		writeStaticHomePage(l, w)
		return
	}

	// Generate HTML with endpoint information
	html := `
<html>
  <head>
    <title>GoTak API</title>
    <style>
      body { font-family: Arial, sans-serif; max-width: 800px; margin: 40px auto; padding: 20px; }
      h1 { color: #333; }
      .endpoint { margin: 20px 0; padding: 15px; border-left: 4px solid #007acc; background: #f8f9fa; }
      .method { font-weight: bold; color: #007acc; text-transform: uppercase; }
      .path { font-family: monospace; color: #333; margin: 5px 0; }
      .description { color: #666; margin: 5px 0; }
      .tag { background: #e1ecf4; color: #39739d; padding: 2px 6px; border-radius: 3px; font-size: 0.8em; margin-right: 5px; }
      a { color: #007acc; text-decoration: none; }
      a:hover { text-decoration: underline; }
    </style>
  </head>
  <body>
    <h1>GoTak API</h1>
    <p>A Tak game server API providing endpoints for game management and gameplay.</p>
    <p><a href="/swagger/">📚 View Swagger Documentation</a></p>
    
    <h2>Available Endpoints</h2>`

	// Sort endpoints by path for consistent display
	for path, methods := range spec.Paths {
		for method, info := range methods {
			html += fmt.Sprintf(`
    <div class="endpoint">
      <div class="method">%s</div>
      <div class="path">%s</div>
      <div class="description">%s</div>
      <div>`, method, path, info.Description)

			for _, tag := range info.Tags {
				html += fmt.Sprintf(`<span class="tag">%s</span>`, tag)
			}

			html += `</div>
    </div>`
		}
	}

	html += `
  </body>
</html>`

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if _, err := w.Write([]byte(html)); err != nil {
		l.Errorw("failed to write response", zap.Error(err))
	}
}

func writeStaticHomePage(l *zap.SugaredLogger, w http.ResponseWriter) {
	html := `
<html>
  <head>
    <title>GoTak API</title>
    <style>
      body { font-family: Arial, sans-serif; max-width: 800px; margin: 40px auto; padding: 20px; }
    </style>
  </head>
  <body>
    <h1>GoTak API</h1>
    <p>A Tak game server API</p>
    <p><a href="/swagger/">📚 View Swagger Documentation</a></p>
    <ul>
      <li>GET /game/{slug} - Get game state</li>
      <li>GET /game/{slug}/{turn} - Get specific turn</li>
      <li>GET /game/new - Create a new game</li>
      <li>POST /game/new - Create a new game</li>
      <li>POST /game/{slug}/move - Make a move in a game</li>
      <li>GET /healthz - Health check</li>
    </ul>
  </body>
</html>`

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if _, err := w.Write([]byte(html)); err != nil {
		l.Errorw("failed to write response", zap.Error(err))
	}
}

// CreateGameRequest represents the request body for creating a new game
type CreateGameRequest struct {
	Size string `json:"size" example:"8" description:"Board size: 4-9 for human games, 4-8 for ai"`
	Mode string `json:"mode" example:"human" description:"Opponent mode: human or ai"`
}

// @Summary Create a new game
// @Description Creates a new Tak game with the specified board size
// @Tags game
// @Accept json
// @Produce json
// @Param game body CreateGameRequest false "Game configuration"
// @Success 201 {object} GameStateResponse
// @Success 307 {string} string "Redirect to game URL"
// @Failure 400 {object} ErrorResponse
// @Failure 500 {object} ErrorResponse
// @Router /game/new [get]
// @Router /game/new [post]
func newGameHandler(w http.ResponseWriter, r *http.Request) {
	l := logging.FromContext(r.Context())
	db, err := getDB()
	if err != nil {
		l.Errorw("could not get db", zap.Error(err))
		if err := Renderer.JSON(w, http.StatusInternalServerError, ErrorResponse{Error: "bad connection to db"}); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}

	user := getMustUserFromContext(r)
	userID := user.ID

	boardSize, mode, err := parseCreateGameRequest(r.Body)
	if err != nil {
		l.Warnw("invalid create game body", zap.Error(err))
		if err := Renderer.JSON(w, http.StatusBadRequest, ErrorResponse{Error: err.Error()}); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}

	slug, err := createGame(db, boardSize, userID, mode)
	if err != nil {
		l.Errorw("could not create game", zap.Error(err))
		status := http.StatusInternalServerError
		if errors.Is(err, errInvalidGameMode) || errors.Is(err, errInvalidBoardSize) {
			status = http.StatusBadRequest
		}
		if err := Renderer.JSON(w, status, map[string]string{"error": err.Error()}); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}

	if wantsJSON(r) {
		state, err := buildGameStateResponse(db, slug)
		if err != nil {
			l.Errorw("could not build game state after create", "slug", slug, zap.Error(err))
			if err := Renderer.JSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()}); err != nil {
				l.Errorw("failed to render JSON", zap.Error(err))
			}
			return
		}
		if err := Renderer.JSON(w, http.StatusCreated, state); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}

	http.Redirect(w, r, fmt.Sprintf("/game/%s", slug), http.StatusTemporaryRedirect)
}

// @Summary Join a waiting game
// @Description Join a game that is waiting for a second player (as black player)
// @Tags game
// @Accept json
// @Produce json
// @Param slug path string true "Game slug identifier"
// @Success 200 {object} MessageResponse
// @Failure 400 {object} ErrorResponse
// @Failure 403 {object} ErrorResponse
// @Failure 500 {object} ErrorResponse
// @Router /game/{slug}/join [post]
func joinGameHandler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	l := logging.FromContext(ctx)
	db, err := getDB()
	if err != nil {
		l.Errorw("could not get db", zap.Error(err))
		if err := Renderer.JSON(w, http.StatusInternalServerError, ErrorResponse{Error: "bad connection to db"}); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}

	slug := ugcPolicy.Sanitize(chi.URLParamFromCtx(ctx, "slug"))

	user := getMustUserFromContext(r)

	err = joinGame(db, slug, user.ID)
	if err != nil {
		l.Errorw("could not join game", "slug", slug, "user_id", user.ID, zap.Error(err))

		statusCode := 500
		if strings.Contains(err.Error(), "already") || strings.Contains(err.Error(), "full") {
			statusCode = 400
		} else if strings.Contains(err.Error(), "can only join") {
			statusCode = 400
		}

		if err := Renderer.JSON(w, statusCode, map[string]string{"error": err.Error()}); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}

	l.Infow("user joined game", "slug", slug, "user_id", user.ID)

	if err := Renderer.JSON(w, 200, map[string]string{
		"message": "successfully joined game",
		"slug":    slug,
		"player":  "black",
	}); err != nil {
		l.Errorw("failed to render JSON", zap.Error(err))
	}
}

// maxRequestBody bounds request bodies for write endpoints.
const maxRequestBody = 64 << 10

// MoveRequest represents the request body for making a move
type MoveRequest struct {
	Player  int    `json:"player" example:"1" description:"Player number (1 or 2)"`
	Text    string `json:"move" example:"c3" description:"Move in PTN notation"`
	Turn    int64  `json:"turn" example:"1" description:"Turn number"`
	Comment string `json:"comment,omitempty" example:"great move" description:"Optional move comment"`
}

// @Summary Make a move in a game
// @Description Submit a move for a specific game
// @Tags game
// @Accept json
// @Produce json
// @Param slug path string true "Game slug identifier"
// @Param move body MoveRequest true "Move details"
// @Success 200 {object} GameStateResponse
// @Failure 400 {object} ErrorResponse
// @Failure 500 {object} ErrorResponse
// @Router /game/{slug}/move [post]
func newMoveHandler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	l := logging.FromContext(ctx)
	db, err := getDB()
	if err != nil {
		l.Errorw("could not get db", zap.Error(err))
		if err := Renderer.JSON(w, http.StatusInternalServerError, ErrorResponse{Error: "bad connection to db"}); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}

	user := getMustUserFromContext(r)

	slug := ugcPolicy.Sanitize(chi.URLParamFromCtx(ctx, "slug"))

	if err := verifyGameParticipation(db, slug, user.ID); err != nil {
		l.Errorw("game participation verification failed", "slug", slug, "user_id", user.ID, zap.Error(err))
		if err := Renderer.JSON(w, 403, map[string]string{"error": "access denied: you are not a participant in this game"}); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}

	game, err := getGame(db, slug)
	if err != nil {
		l.Errorw("could not get game", "slug", slug, zap.Error(err))
		if err := Renderer.JSON(w, 500, map[string]string{"error": err.Error()}); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}

	var data MoveRequest

	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody)
	if err := json.NewDecoder(r.Body).Decode(&data); err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			l.Warnw("body too large", zap.Error(err))
			if err := Renderer.JSON(w, http.StatusRequestEntityTooLarge, ErrorResponse{Error: "request body too large"}); err != nil {
				l.Errorw("failed to render JSON", zap.Error(err))
			}
			return
		}
		l.Errorw("could not read body", zap.Error(err))
		if err := Renderer.JSON(w, http.StatusBadRequest, ErrorResponse{Error: err.Error()}); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}

	if data.Text == "" {
		l.Errorw("empty request", "data", data)
		if err := Renderer.JSON(w, 400, map[string]string{"error": "empty move text"}); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}

	if data.Player != gotak.PlayerWhite && data.Player != gotak.PlayerBlack {
		l.Errorw("invalid player", "player", data.Player)
		if err := Renderer.JSON(w, 400, map[string]string{"error": "invalid player"}); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}

	userPlayerNumber, err := getPlayerNumber(db, slug, user.ID)
	if err != nil {
		l.Errorw("could not get player number", "slug", slug, "user_id", user.ID, zap.Error(err))
		if err := Renderer.JSON(w, 500, map[string]string{"error": "internal server error"}); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}

	if data.Player != userPlayerNumber {
		l.Errorw("player mismatch", "requested_player", data.Player, "user_player", userPlayerNumber)
		if err := Renderer.JSON(w, 403, map[string]string{"error": "you can only make moves as your assigned player"}); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}

	var dbGame Game
	if err := db.Where("slug = ?", slug).First(&dbGame).Error; err != nil {
		l.Errorw("could not get game state", "slug", slug, zap.Error(err))
		if err := Renderer.JSON(w, 500, map[string]string{"error": "could not verify game state"}); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}

	if dbGame.CurrentPlayer != data.Player {
		l.Errorw("not player's turn", "current_player", dbGame.CurrentPlayer, "requested_player", data.Player)
		if err := Renderer.JSON(w, 400, map[string]string{"error": "it's not your turn"}); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}

	winner, gameOver := game.GameOver()
	if gameOver {
		l.Errorw("game already over", "winner", winner)
		if err := Renderer.JSON(w, 400, map[string]string{"error": fmt.Sprintf("game is over, winner: %d", winner)}); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}

	err = replayMoves(game)
	if err != nil {
		l.Errorw("could not replay moves", zap.Error(err))
		if err := Renderer.JSON(w, 500, map[string]string{"error": "could not replay game state"}); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}

	err = game.DoSingleMove(data.Text, data.Player)
	if err != nil {
		l.Errorw("invalid move", "move", data.Text, "player", data.Player, zap.Error(err))
		if err := Renderer.JSON(w, 400, map[string]string{"error": fmt.Sprintf("invalid move: %v", err)}); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}

	currentTurn := plyTurn(game)

	comment := sanitizeComment(data.Comment)
	if err := insertMoveWithComment(db, game.ID, data.Player, data.Text, currentTurn, comment); err != nil {
		l.Errorw("could not insert move", "data", data, zap.Error(err))
		if err := Renderer.JSON(w, 500, map[string]string{"error": "could not save move"}); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}

	// Reload the game state to get updated turns from database.
	game, err = getGame(db, slug)
	if err != nil {
		l.Errorw("could not reload game after move", "slug", slug, zap.Error(err))
		if err := Renderer.JSON(w, 500, map[string]string{"error": "could not reload game state"}); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}

	// Update current player to switch turns.
	var nextPlayer int
	if len(game.Turns) > 0 {
		lastTurn := game.Turns[len(game.Turns)-1]
		if lastTurn.First != nil && lastTurn.Second != nil {
			nextPlayer = gotak.PlayerWhite
		} else {
			if data.Player == gotak.PlayerWhite {
				nextPlayer = gotak.PlayerBlack
			} else {
				nextPlayer = gotak.PlayerWhite
			}
		}
	} else {
		nextPlayer = gotak.PlayerWhite
	}

	if err := db.Model(&Game{}).Where("slug = ?", slug).Update("current_player", nextPlayer).Error; err != nil {
		l.Errorw("could not update current player", "slug", slug, "next_player", nextPlayer, zap.Error(err))
		if err := Renderer.JSON(w, 500, map[string]string{"error": "could not update turn"}); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}

	winner, gameOver = game.GameOver()
	if gameOver {
		err = updateGameStatus(db, game.Slug, winner)
		if err != nil {
			l.Errorw("could not update game status", zap.Error(err))
		}
	}

	state, err := buildGameStateResponse(db, slug)
	if err != nil {
		l.Errorw("could not build game state", "slug", slug, zap.Error(err))
		if err := Renderer.JSON(w, 500, map[string]string{"error": "could not build game state"}); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}

	if err := Renderer.JSON(w, http.StatusOK, state); err != nil {
		l.Errorw("failed to render JSON", zap.Error(err))
	}
}

// AnnotateRequest represents the request body for annotating a move.
type AnnotateRequest struct {
	Turn    int64  `json:"turn" example:"1" description:"Turn number"`
	Player  int    `json:"player" example:"1" description:"Player number (1 or 2)"`
	Comment string `json:"comment" example:"blunder" description:"Annotation comment"`
}

// sanitizeComment cleans an annotation comment using ugcPolicy, unescapes
// HTML entities produced by bluemonday, normalizes internal whitespace,
// removes braces to keep PTN valid, and truncates to 500 characters.
func sanitizeComment(raw string) string {
	cleaned := ugcPolicy.Sanitize(raw)
	cleaned = html.UnescapeString(cleaned)
	cleaned = strings.ReplaceAll(cleaned, "{", "")
	cleaned = strings.ReplaceAll(cleaned, "}", "")
	cleaned = strings.Join(strings.Fields(cleaned), " ")
	runes := []rune(cleaned)
	if len(runes) > 500 {
		runes = runes[:500]
	}
	return string(runes)
}

// @Summary Annotate a move
// @Description Add or update a comment on a specific move
// @Tags game
// @Accept json
// @Produce json
// @Param slug path string true "Game slug identifier"
// @Param annotation body AnnotateRequest true "Annotation details"
// @Success 200 {object} ReplayStep
// @Failure 400 {object} ErrorResponse
// @Failure 403 {object} ErrorResponse
// @Failure 404 {object} ErrorResponse
// @Failure 500 {object} ErrorResponse
// @Router /game/{slug}/annotate [post]
func annotateHandler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	l := logging.FromContext(ctx)
	db, err := getDB()
	if err != nil {
		l.Errorw("could not get db", zap.Error(err))
		if err := Renderer.JSON(w, http.StatusInternalServerError, ErrorResponse{Error: "bad connection to db"}); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}

	user := getMustUserFromContext(r)
	slug := ugcPolicy.Sanitize(chi.URLParamFromCtx(ctx, "slug"))

	var data AnnotateRequest
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody)
	if err := json.NewDecoder(r.Body).Decode(&data); err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			l.Warnw("body too large", zap.Error(err))
			if err := Renderer.JSON(w, http.StatusRequestEntityTooLarge, ErrorResponse{Error: "request body too large"}); err != nil {
				l.Errorw("failed to render JSON", zap.Error(err))
			}
			return
		}
		l.Errorw("could not read body", zap.Error(err))
		if err := Renderer.JSON(w, http.StatusBadRequest, ErrorResponse{Error: "invalid request body"}); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}

	if data.Player != gotak.PlayerWhite && data.Player != gotak.PlayerBlack {
		l.Errorw("invalid player", "player", data.Player)
		if err := Renderer.JSON(w, http.StatusBadRequest, ErrorResponse{Error: "invalid player"}); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}

	if data.Turn <= 0 {
		l.Errorw("invalid turn", "turn", data.Turn)
		if err := Renderer.JSON(w, http.StatusBadRequest, ErrorResponse{Error: "turn must be positive"}); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}

	var dbGame Game
	if err := db.Where("slug = ?", slug).First(&dbGame).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			l.Warnw("game not found", "slug", slug)
			if err := Renderer.JSON(w, http.StatusNotFound, ErrorResponse{Error: "game not found"}); err != nil {
				l.Errorw("failed to render JSON", zap.Error(err))
			}
			return
		}
		l.Errorw("could not get game", "slug", slug, zap.Error(err))
		if err := Renderer.JSON(w, http.StatusInternalServerError, ErrorResponse{Error: "could not query game"}); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}

	if err := verifyGameParticipation(db, slug, user.ID); err != nil {
		l.Errorw("game participation verification failed", "slug", slug, "user_id", user.ID, zap.Error(err))
		if err := Renderer.JSON(w, http.StatusForbidden, ErrorResponse{Error: "access denied: you are not a participant in this game"}); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}

	userPlayerNumber, err := getPlayerNumber(db, slug, user.ID)
	if err != nil {
		l.Errorw("could not get player number", "slug", slug, "user_id", user.ID, zap.Error(err))
		if err := Renderer.JSON(w, http.StatusInternalServerError, ErrorResponse{Error: "internal server error"}); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}

	if data.Player != userPlayerNumber {
		l.Errorw("player mismatch", "requested_player", data.Player, "user_player", userPlayerNumber)
		if err := Renderer.JSON(w, http.StatusForbidden, ErrorResponse{Error: "you can only annotate your own moves"}); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}

	var move Move
	if err := db.Where("game_id = ? AND turn = ? AND player = ?", dbGame.ID, data.Turn, data.Player).First(&move).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			l.Warnw("move not found", "game_id", dbGame.ID, "turn", data.Turn, "player", data.Player)
			if err := Renderer.JSON(w, http.StatusNotFound, ErrorResponse{Error: "move not found"}); err != nil {
				l.Errorw("failed to render JSON", zap.Error(err))
			}
			return
		}
		l.Errorw("could not query move", zap.Error(err))
		if err := Renderer.JSON(w, http.StatusInternalServerError, ErrorResponse{Error: "could not query move"}); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}

	cleaned := sanitizeComment(data.Comment)
	if err := db.Model(&Move{}).Where("id = ?", move.ID).Update("comment", cleaned).Error; err != nil {
		l.Errorw("could not update move comment", zap.Error(err))
		if err := Renderer.JSON(w, http.StatusInternalServerError, ErrorResponse{Error: "could not update move comment"}); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}

	game, err := getGame(db, slug)
	if err != nil {
		l.Errorw("could not reload game", "slug", slug, zap.Error(err))
		if err := Renderer.JSON(w, http.StatusInternalServerError, ErrorResponse{Error: "could not reload game state"}); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}

	times, err := loadMoveTimestamps(db, game.ID)
	if err != nil {
		times = nil
	}

	steps, err := buildReplaySteps(game, times)
	if err != nil {
		l.Errorw("could not build replay steps", "slug", slug, zap.Error(err))
		if err := Renderer.JSON(w, http.StatusInternalServerError, ErrorResponse{Error: "could not build replay"}); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}

	for _, step := range steps {
		if step.Turn == data.Turn && step.Player == data.Player {
			if err := Renderer.JSON(w, http.StatusOK, step); err != nil {
				l.Errorw("failed to render JSON", zap.Error(err))
			}
			return
		}
	}

	if err := Renderer.JSON(w, http.StatusNotFound, ErrorResponse{Error: "step not found in replay"}); err != nil {
		l.Errorw("failed to render JSON", zap.Error(err))
	}
}

// @Summary Get game state
// @Description Returns the current state of a game
// @Tags game
// @Accept json
// @Produce json
// @Param slug path string true "Game slug identifier"
// @Success 200 {object} GameStateResponse
// @Failure 404 {object} ErrorResponse
// @Failure 500 {object} ErrorResponse
// @Router /game/{slug} [get]
func getGameHandler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	l := logging.FromContext(ctx)
	db, err := getDB()
	if err != nil {
		l.Errorw("could not get db", zap.Error(err))
		if err := Renderer.JSON(w, http.StatusInternalServerError, ErrorResponse{Error: "bad connection to db"}); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}

	slug := ugcPolicy.Sanitize(chi.URLParamFromCtx(ctx, "slug"))
	state, err := buildGameStateResponse(db, slug)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			if err := Renderer.JSON(w, http.StatusNotFound, ErrorResponse{Error: "game not found"}); err != nil {
				l.Errorw("failed to render JSON", zap.Error(err))
			}
			return
		}
		l.Errorw("could not get game", "slug", slug, zap.Error(err))
		if err := Renderer.JSON(w, 500, map[string]string{"error": err.Error()}); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}

	if err := Renderer.JSON(w, http.StatusOK, state); err != nil {
		l.Errorw("failed to render JSON", zap.Error(err))
	}
}

// @Summary Get specific turn
// @Description Returns the state of a game at a specific turn
// @Tags game
// @Accept json
// @Produce json
// @Param slug path string true "Game slug identifier"
// @Param turn path int true "Turn number"
// @Success 200 {object} gotak.Turn
// @Failure 500 {object} ErrorResponse
// @Router /game/{slug}/{turn} [get]
func getTurnHandler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	l := logging.FromContext(ctx)
	db, err := getDB()
	if err != nil {
		l.Errorw("could not get db", zap.Error(err))
		if err := Renderer.JSON(w, http.StatusInternalServerError, ErrorResponse{Error: "bad connection to db"}); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}

	slug := ugcPolicy.Sanitize(chi.URLParamFromCtx(ctx, "slug"))
	game, err := getGame(db, slug)
	if err != nil {
		l.Errorw("could not get game", "slug", slug, zap.Error(err))
		if err := Renderer.JSON(w, 500, map[string]string{"error": err.Error()}); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}

	turnStr := ugcPolicy.Sanitize(chi.URLParamFromCtx(ctx, "turn"))
	turnNum, err := strconv.ParseInt(turnStr, 10, 0)
	if err != nil {
		l.Errorw("could not parse turn", "slug", slug, "turn", turnStr, zap.Error(err))
		if err := Renderer.JSON(w, 500, map[string]string{"error": err.Error()}); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}
	turn, err := game.GetTurn(turnNum)
	if err != nil {
		l.Errorw("could not get turn", "slug", slug, "turn", turnNum, zap.Error(err))
		if err := Renderer.JSON(w, 500, map[string]string{"error": err.Error()}); err != nil {
			l.Errorw("failed to render JSON", zap.Error(err))
		}
		return
	}

	if err := Renderer.JSON(w, http.StatusOK, turn); err != nil {
		l.Errorw("failed to render JSON", zap.Error(err))
	}
}

// @Summary Health check
// @Description Returns service health status
// @Tags health
// @Accept json
// @Produce json
// @Success 200 {object} HealthResponse
// @Router /healthz [get]
func healthCheckHandler(w http.ResponseWriter, r *http.Request) {
	l := logging.FromContext(r.Context())
	if err := Renderer.JSON(w, http.StatusOK, HealthResponse{
		Healthy:  "true",
		Revision: os.Getenv("GIT_REVISION"),
		Tag:      os.Getenv("GIT_TAG"),
		Branch:   os.Getenv("GIT_BRANCH"),
	}); err != nil {
		l.Errorw("failed to render JSON", zap.Error(err))
	}
}

func notFoundHandler(w http.ResponseWriter, r *http.Request) {
	l := logging.FromContext(r.Context())
	if err := Renderer.JSON(w, http.StatusNotFound, ErrorResponse{
		Error: "404: This page could not be found",
	}); err != nil {
		l.Errorw("failed to render JSON", zap.Error(err))
	}
}

// parseCreateGameRequest reads an optional CreateGameRequest body. An
// empty body means an 8x8 human game; a body that does not decode is an
// error rather than a silent default.
func parseCreateGameRequest(body io.Reader) (int, string, error) {
	size, mode := 8, "human"
	if body == nil {
		return size, mode, nil
	}
	var data CreateGameRequest
	if err := json.NewDecoder(body).Decode(&data); err != nil {
		if errors.Is(err, io.EOF) {
			return size, mode, nil
		}
		return 0, "", errors.New("invalid request body")
	}
	if data.Size != "" {
		i, err := strconv.Atoi(data.Size)
		if err != nil {
			return 0, "", errors.New("size must be a number")
		}
		size = i
	}
	if data.Mode != "" {
		mode = data.Mode
	}
	return size, mode, nil
}
