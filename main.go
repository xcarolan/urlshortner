// main.go
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// =================================================================================
// Configuration & Global State
// =================================================================================

const (
	// Base for our Base62 encoding.
	base62Chars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	base        = uint64(len(base62Chars))
	// The domain for the shortened URLs. In a real app, this would be your short domain.
	// It's read from an environment variable or defaults to localhost.
	appDomain = "http://localhost:8080"
	// Key for the Redis counter used to generate unique IDs.
	redisCounterKey = "url_shortener_counter"
)

// AppContext holds the application's dependencies, like the database client.
// This is a good practice for dependency injection.
type AppContext struct {
	rdb *redis.Client
}

// URLData represents the structure of the data we store in Redis for each short URL.
// Storing it as a JSON string allows us to include metadata easily.
type URLData struct {
	LongURL      string    `json:"long_url"`
	CreatedAt    time.Time `json:"created_at"`
	ExpiresAt    time.Time `json:"expires_at,omitempty"` // omitempty means it won't be in JSON if it's the zero value
	RequestCount int       `json:"request_count"`
}

// =================================================================================
// Core Logic: Short Code Generation
// =================================================================================

// toBase62 converts a unique integer ID into a short, non-sequential string.
// This is the core of our short URL generation, making them unpredictable.
// For example, ID 1000 becomes "g8".
func toBase62(n uint64) string {
	if n == 0 {
		return string(base62Chars[0])
	}

	var encodedBuilder strings.Builder
	for n > 0 {
		remainder := n % base
		encodedBuilder.WriteByte(base62Chars[remainder])
		n /= base
	}

	// The result is reversed, so we need to reverse it back.
	return reverseString(encodedBuilder.String())
}

// reverseString is a helper function to reverse the result from toBase62.
func reverseString(s string) string {
	runes := []rune(s)
	for i, j := 0, len(runes)-1; i < j; i, j = i+1, j-1 {
		runes[i], runes[j] = runes[j], runes[i]
	}
	return string(runes)
}

// =================================================================================
// API Handlers (Low-Level Design Implementation)
// =================================================================================

// CreateShortURLHandler handles the `POST /api/v1/url` endpoint.
// It takes a long URL, generates a short code, stores it, and returns the short URL.
func (app *AppContext) CreateShortURLHandler(c *gin.Context) {
	// 1. Parse and validate the incoming JSON request.
	var req struct {
		URL        string `json:"url" binding:"required,url"`
		TTLMinutes int    `json:"ttl_minutes"` // Optional TTL
	}

	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body or URL"})
		return
	}

	// 2. Generate a new unique ID using Redis's atomic INCR command.
	// This is a highly scalable way to get a unique number for each URL.
	ctx := context.Background()
	id, err := app.rdb.Incr(ctx, redisCounterKey).Result()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not generate unique ID"})
		return
	}

	// 3. Convert the unique ID to a short code using Base62 encoding.
	shortCode := toBase62(uint64(id))

	// 4. Prepare the data to be stored.
	data := URLData{
		LongURL:   req.URL,
		CreatedAt: time.Now().UTC(),
	}

	// Calculate expiration if TTL is provided.
	var expiration time.Duration
	if req.TTLMinutes > 0 {
		expiration = time.Duration(req.TTLMinutes) * time.Minute
		data.ExpiresAt = time.Now().UTC().Add(expiration)
	} else {
		// A TTL of 0 means the key persists forever.
		expiration = 0
	}

	// 5. Store the mapping in Redis.
	// We serialize the URLData struct to JSON to store it.
	jsonData, err := json.Marshal(data)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not serialize data"})
		return
	}

	// The SET command in Redis will create the key if it doesn't exist, or update it if it does.
	// The `expiration` duration handles the TTL.
	if err := app.rdb.Set(ctx, shortCode, jsonData, expiration).Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not save URL to database"})
		return
	}

	// 6. Return the successful response.
	fullShortURL := fmt.Sprintf("%s/%s", getAppDomain(), shortCode)
	c.JSON(http.StatusCreated, gin.H{"short_url": fullShortURL})
}

// RedirectHandler handles the `GET /{short_code}` endpoint.
// This is the read-heavy path, so it must be fast.
func (app *AppContext) RedirectHandler(c *gin.Context) {
	shortCode := c.Param("short_code")
	ctx := context.Background()

	// 1. Attempt to fetch the data from Redis.
	// This is our "read-through cache" step. Since Redis is both our cache and DB,
	// this one operation serves both purposes. If the key has expired, Redis
	// will return a `redis.Nil` error.
	val, err := app.rdb.Get(ctx, shortCode).Result()
	if err == redis.Nil {
		// Key does not exist or has expired.
		c.JSON(http.StatusNotFound, gin.H{"error": "Short URL not found"})
		return
	} else if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}

	// 2. Deserialize the JSON data.
	var data URLData
	if err := json.Unmarshal([]byte(val), &data); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to parse stored data"})
		return
	}

	// 3. Issue the redirect.
	// HTTP 301 Moved Permanently is appropriate here and good for SEO.
	c.Redirect(http.StatusMovedPermanently, data.LongURL)
}

// =================================================================================
// Main Application Setup
// =================================================================================

// getEnv is a helper to read an environment variable or return a default value.
func getEnv(key, fallback string) string {
	if value, ok := os.LookupEnv(key); ok {
		return value
	}
	return fallback
}

func getAppDomain() string {
	return getEnv("APP_DOMAIN", appDomain)
}

func main() {
	// --- Project Structure Note ---
	// In a larger application, this `main` function would be in `/cmd/url-shortener/main.go`.
	// The handlers would be in `/internal/handlers/`, and the core logic like `toBase62`
	// would be in `/pkg/shortener/`. The Redis interaction logic would be in
	// `/internal/storage/`. This single-file structure is for demonstration purposes.

	// --- Database Connection ---
	redisAddr := getEnv("REDIS_ADDR", "localhost:6379")
	rdb := redis.NewClient(&redis.Options{
		Addr:     redisAddr,
		Password: "", // no password set
		DB:       0,  // use default DB
	})

	// Ping Redis to ensure the connection is alive.
	if _, err := rdb.Ping(context.Background()).Result(); err != nil {
		panic(fmt.Sprintf("Failed to connect to Redis: %v", err))
	}

	fmt.Printf("Successfully connected to Redis at %s\n", redisAddr)

	// Initialize the application context with the database client.
	app := &AppContext{rdb: rdb}

	// --- Gin Router Setup ---
	router := gin.Default()

	// API endpoint for creating a short URL.
	router.POST("/api/v1/url", app.CreateShortURLHandler)

	// Redirect endpoint. This is the main functionality.
	router.GET("/:short_code", app.RedirectHandler)

	// --- Start Server ---
	port := getEnv("PORT", "8080")
	fmt.Printf("Starting server on port %s\n", port)
	if err := router.Run(":" + port); err != nil {
		panic(fmt.Sprintf("Failed to start server: %v", err))
	}
}
