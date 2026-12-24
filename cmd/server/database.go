package main

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"sync"

	"github.com/ifo/sanic"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormtracing "gorm.io/plugin/opentelemetry/tracing"
	"moul.io/zapgorm2"

	"go.icco.me/gotak"
)

var (
	dbMu       sync.Mutex
	dbConn     *gorm.DB
	dbOverride *gorm.DB
)

// getDB returns the process-wide connection pool, opening and migrating it
// on first use. A failed open is not cached, so the next call retries.
func getDB() (*gorm.DB, error) {
	dbMu.Lock()
	defer dbMu.Unlock()
	if dbOverride != nil {
		return dbOverride, nil
	}
	if dbConn != nil {
		return dbConn, nil
	}

	db, err := openDB(os.Getenv("DATABASE_URL"))
	if err != nil {
		return nil, err
	}
	dbConn = db
	return db, nil
}

func openDB(dbURL string) (*gorm.DB, error) {
	if dbURL == "" {
		return nil, fmt.Errorf("DATABASE_URL is empty")
	}

	gormLogger := zapgorm2.New(log.Desugar())
	gormLogger.IgnoreRecordNotFoundError = true
	config := &gorm.Config{
		Logger: gormLogger,
	}

	db, err := gorm.Open(postgres.Open(dbURL), config)
	if err != nil {
		return nil, err
	}

	if err := db.Use(gormtracing.NewPlugin(gormtracing.WithoutMetrics(), gormtracing.WithoutQueryVariables())); err != nil {
		return nil, errors.Join(fmt.Errorf("failed to use tracing plugin: %w", err), closeDB(db))
	}

	if err := AutoMigrate(db); err != nil {
		return nil, errors.Join(fmt.Errorf("failed to run auto-migration: %w", err), closeDB(db))
	}

	return db, nil
}

func closeDB(db *gorm.DB) error {
	sqlDB, err := db.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}

// slugWorker is shared across createGame calls so back-to-back creations within
// the same second use distinct sequence numbers rather than colliding.
var slugWorker = sanic.NewWorker7()

func createGame(db *gorm.DB, size int, userID int64, mode string) (string, error) {
	if userID == 0 {
		return "", fmt.Errorf("user authentication required")
	}

	normalizedMode, err := normalizeGameMode(mode)
	if err != nil {
		return "", err
	}

	if err := validateBoardSize(size, normalizedMode); err != nil {
		return "", err
	}

	id := slugWorker.NextID()
	slug := slugWorker.IDString(id)

	status := "waiting" // Waiting for second human player
	if normalizedMode == "ai" {
		status = "active" // AI games are ready to play immediately
	}

	game := Game{
		Slug:          slug,
		WhitePlayerID: &userID, // Creator becomes white player
		Status:        status,
	}

	if err := db.Create(&game).Error; err != nil {
		return "", err
	}

	if err := updateTag(db, slug, "Size", strconv.Itoa(size)); err != nil {
		return "", err
	}

	return slug, updateTag(db, slug, "Mode", normalizedMode)
}

func updateTag(db *gorm.DB, slug, key, value string) error {
	var game Game
	if err := db.Where("slug = ?", slug).First(&game).Error; err != nil {
		return err
	}

	tag := Tag{
		GameID: game.ID,
		Key:    key,
		Value:  value,
	}

	return db.Create(&tag).Error
}

func insertMove(db *gorm.DB, gameID int64, player int, text string, turnNumber int64) error {
	return insertMoveWithComment(db, gameID, player, text, turnNumber, "")
}

// insertMoveWithComment saves a move with an optional annotation comment.
func insertMoveWithComment(db *gorm.DB, gameID int64, player int, text string, turnNumber int64, comment string) error {
	move := Move{
		GameID:  gameID,
		Player:  player,
		Text:    text,
		Turn:    turnNumber,
		Comment: comment,
	}

	return db.Create(&move).Error
}

func getGameID(db *gorm.DB, slug string) (int64, error) {
	var game Game
	if err := db.Where("slug = ?", slug).First(&game).Error; err != nil {
		return 0, err
	}
	return game.ID, nil
}

// errMissingSizeTag is distinct from gorm.ErrRecordNotFound so a corrupt game is not reported as missing.
var errMissingSizeTag = errors.New("game has no Size tag")

func getGame(db *gorm.DB, slug string) (*gotak.Game, error) {
	id, err := getGameID(db, slug)
	if err != nil {
		return nil, err
	}

	// Get Size
	var tag Tag
	if err := db.Where("game_id = ? AND key = ?", id, "Size").First(&tag).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, fmt.Errorf("game %d: %w", id, errMissingSizeTag)
		}
		return nil, err
	}

	size, err := strconv.ParseInt(tag.Value, 10, 64)
	if err != nil {
		return nil, err
	}

	// Init game
	game, err := gotak.NewGame(size, id, slug)
	if err != nil {
		return game, err
	}

	err = getTurns(db, game)
	if err != nil {
		return game, err
	}

	err = getMeta(db, game)
	if err != nil {
		return game, err
	}

	// Replay moves to update board state
	err = replayMoves(game)
	if err != nil {
		return game, err
	}

	return game, nil
}

func getTurns(db *gorm.DB, game *gotak.Game) error {
	var moves []Move
	if err := db.Where("game_id = ?", game.ID).Order("turn, created_at").Find(&moves).Error; err != nil {
		return err
	}

	for _, move := range moves {
		currentTurn, err := game.GetTurn(move.Turn)
		if err != nil {
			return err
		}

		mv, err := gotak.NewMove(move.Text)
		if err != nil {
			return err
		}
		mv.Comment = move.Comment

		// White player always goes first, Black player always goes second
		if move.Player == gotak.PlayerWhite {
			currentTurn.First = mv
		} else if move.Player == gotak.PlayerBlack {
			currentTurn.Second = mv
		}

		game.UpdateTurn(currentTurn)
	}

	return nil
}

func getMeta(db *gorm.DB, game *gotak.Game) error {
	var tags []Tag
	if err := db.Where("game_id = ?", game.ID).Order("created_at").Find(&tags).Error; err != nil {
		return err
	}

	for _, tag := range tags {
		err := game.UpdateMeta(tag.Key, tag.Value)
		if err != nil {
			return err
		}
	}

	return nil
}

// replayMoves replays all moves in a game to restore board state
func replayMoves(game *gotak.Game) error {
	// Reset board
	err := game.Board.Init()
	if err != nil {
		return err
	}

	// Replay all moves in order
	for _, turn := range game.Turns {
		if turn.First != nil {
			if turn.Number == 1 {
				// First turn: white places black stone
				err = game.Board.DoMove(turn.First, gotak.PlayerBlack)
			} else {
				err = game.Board.DoMove(turn.First, gotak.PlayerWhite)
			}
			if err != nil {
				return fmt.Errorf("error replaying turn %d first move: %w", turn.Number, err)
			}
		}

		if turn.Second != nil {
			if turn.Number == 1 {
				// First turn: black places white stone
				err = game.Board.DoMove(turn.Second, gotak.PlayerWhite)
			} else {
				err = game.Board.DoMove(turn.Second, gotak.PlayerBlack)
			}
			if err != nil {
				return fmt.Errorf("error replaying turn %d second move: %w", turn.Number, err)
			}
		}
	}

	return nil
}

// updateGameStatus marks the game as finished and records the winner.
func updateGameStatus(db *gorm.DB, slug string, winner int) error {
	result := db.Model(&Game{}).Where("slug = ?", slug).Updates(Game{
		Status: "finished",
		Winner: winner,
	})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

// verifyGameParticipation checks if the user is a participant in the specified game
func verifyGameParticipation(db *gorm.DB, slug string, userID int64) error {
	var game Game
	if err := db.Where("slug = ?", slug).First(&game).Error; err != nil {
		return err
	}

	// Check if user is white player
	if game.WhitePlayerID != nil && *game.WhitePlayerID == userID {
		return nil
	}

	// Check if user is black player
	if game.BlackPlayerID != nil && *game.BlackPlayerID == userID {
		return nil
	}

	return fmt.Errorf("unauthorized: user is not a participant in this game")
}

// joinGame allows a user to join a waiting game as the black player
func joinGame(db *gorm.DB, slug string, userID int64) error {
	var game Game
	if err := db.Where("slug = ?", slug).First(&game).Error; err != nil {
		return err
	}

	// Can't join if already a participant
	if game.WhitePlayerID != nil && *game.WhitePlayerID == userID {
		return fmt.Errorf("user is already the white player in this game")
	}

	if game.BlackPlayerID != nil {
		if *game.BlackPlayerID == userID {
			return fmt.Errorf("user is already the black player in this game")
		}
		return fmt.Errorf("game is full - both players already assigned")
	}

	// Can only join games that are waiting
	if game.Status != "waiting" {
		return fmt.Errorf("can only join games with 'waiting' status")
	}

	// Update game with black player and change status to active
	updates := Game{
		BlackPlayerID: &userID,
		Status:        "active",
	}

	result := db.Model(&game).Where("slug = ?", slug).Updates(updates)
	if result.Error != nil {
		return result.Error
	}

	if result.RowsAffected == 0 {
		return fmt.Errorf("failed to join game - no rows affected")
	}

	return nil
}

// getPlayerNumber returns the player number (1 for white, 2 for black) for a user in a game
func getPlayerNumber(db *gorm.DB, slug string, userID int64) (int, error) {
	var game Game
	if err := db.Where("slug = ?", slug).First(&game).Error; err != nil {
		return 0, err
	}

	if game.WhitePlayerID != nil && *game.WhitePlayerID == userID {
		return 1, nil // PlayerWhite
	}

	if game.BlackPlayerID != nil && *game.BlackPlayerID == userID {
		return 2, nil // PlayerBlack
	}

	return 0, fmt.Errorf("user is not a participant in this game")
}
