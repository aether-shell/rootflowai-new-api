package middleware

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-contrib/static"
	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func useRateLimitMiniRedis(t *testing.T) (*miniredis.Miniredis, *redis.Client) {
	t.Helper()

	previousRedisEnabled := common.RedisEnabled
	previousRedisClient := common.RDB
	redisServer := miniredis.RunT(t)
	redisClient := redis.NewClient(&redis.Options{Addr: redisServer.Addr()})
	require.NoError(t, redisClient.Ping(context.Background()).Err())

	common.RedisEnabled = true
	common.RDB = redisClient
	t.Cleanup(func() {
		_ = redisClient.Close()
		common.RedisEnabled = previousRedisEnabled
		common.RDB = previousRedisClient
	})

	return redisServer, redisClient
}

func performRateLimitRequest(router http.Handler, path string, remoteAddr string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, path, nil)
	request.RemoteAddr = remoteAddr
	router.ServeHTTP(recorder, request)
	return recorder
}

func TestRedisIPRateLimiterThresholdTTLAndNamespace(t *testing.T) {
	gin.SetMode(gin.TestMode)
	redisServer, _ := useRateLimitMiniRedis(t)

	router := gin.New()
	require.NoError(t, router.SetTrustedProxies(nil))
	router.GET("/limited", rateLimitFactory(2, 37, "TEST"), func(c *gin.Context) {
		c.Status(http.StatusNoContent)
	})

	remoteAddr := "192.0.2.10:12345"
	legacyKey := "rateLimit:TEST192.0.2.10"
	_, err := redisServer.Push(legacyKey, "legacy-list-entry")
	require.NoError(t, err)
	assert.Equal(t, http.StatusNoContent, performRateLimitRequest(router, "/limited", remoteAddr).Code)
	assert.Equal(t, http.StatusNoContent, performRateLimitRequest(router, "/limited", remoteAddr).Code)
	limitedResponse := performRateLimitRequest(router, "/limited", remoteAddr)
	assert.Equal(t, http.StatusTooManyRequests, limitedResponse.Code)
	assert.Equal(t, "37", limitedResponse.Header().Get("Retry-After"))

	key := redisIPRateLimitKey("TEST", "192.0.2.10")
	count, err := redisServer.Get(key)
	require.NoError(t, err)
	assert.Equal(t, "3", count)
	assert.Equal(t, 37*time.Second, redisServer.TTL(key))
	assert.True(t, redisServer.Exists(legacyKey), "the v2 counter must not touch an old list key")
}

func TestTokenKeyRateLimitExemptsOnlyAuthenticatedPortalProof(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useRateLimitMiniRedis(t)
	previousEnabled, previousLimit := common.CriticalRateLimitEnable, common.CriticalRateLimitNum
	common.CriticalRateLimitEnable, common.CriticalRateLimitNum = true, 1
	t.Cleanup(func() {
		common.CriticalRateLimitEnable, common.CriticalRateLimitNum = previousEnabled, previousLimit
	})
	secret := []byte(strings.Repeat("test", 8))
	t.Setenv("PORTAL_KEY_RATE_LIMIT_SECRET", hex.EncodeToString(secret))
	router := gin.New()
	require.NoError(t, router.SetTrustedProxies(nil))
	auth := func(ctx *gin.Context) {
		if ctx.GetHeader("X-Test-Auth") != "authenticated" {
			ctx.AbortWithStatus(http.StatusUnauthorized)
			return
		}
		ctx.Set("id", 42)
	}
	response := func(ctx *gin.Context) { ctx.Status(http.StatusNoContent) }
	router.POST("/api/token/:id/key", auth, TokenKeyCriticalRateLimit(), response)
	router.POST("/api/token/batch/keys", auth, CriticalRateLimit(), response)
	post := func(path, authorization string, proofs ...string) int {
		request := httptest.NewRequest(http.MethodPost, path, nil)
		request.RemoteAddr = "192.0.2.10:12345"
		request.Header.Set("X-Test-Auth", authorization)
		for _, proof := range proofs {
			request.Header.Add("X-Portal-Key-Proof", proof)
		}
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		return recorder.Code
	}
	proof := func(path string, userID int, timestamp int64) string {
		mac := hmac.New(sha256.New, secret)
		_, _ = fmt.Fprintf(mac, "POST\n%s\n%d\n%d", path, userID, timestamp)
		return fmt.Sprintf("%d.%x", timestamp, mac.Sum(nil))
	}
	const keyPath = "/api/token/19/key"
	const authenticated = "authenticated"
	now := time.Now().Unix()
	valid := proof(keyPath, 42, now)
	assert.Equal(t, http.StatusNoContent, post(keyPath, authenticated))
	assert.Equal(t, http.StatusTooManyRequests, post(keyPath, authenticated))
	assert.Equal(t, http.StatusNoContent, post(keyPath, authenticated, valid))
	assert.Equal(t, http.StatusUnauthorized, post(keyPath, "", valid))
	assert.Equal(t, http.StatusTooManyRequests, post(keyPath, authenticated, "invalid"))
	assert.Equal(t, http.StatusTooManyRequests, post(keyPath, authenticated, valid, valid))
	assert.Equal(t, http.StatusTooManyRequests, post(keyPath, authenticated, proof(keyPath, 43, now)))
	assert.Equal(t, http.StatusTooManyRequests, post(keyPath, authenticated, proof(keyPath, 42, now-31)))
	assert.Equal(t, http.StatusTooManyRequests, post("/api/token/20/key", authenticated, valid))
	assert.Equal(t, http.StatusTooManyRequests, post("/api/token/batch/keys", authenticated, proof("/api/token/batch/keys", 42, now)))
}

func TestTokenReadPollingDoesNotBlockLoginOrRefresh(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("LOGIN_RATE_LIMIT_OVERRIDES", "")
	for _, backend := range []string{"redis", "memory"} {
		t.Run(backend, func(t *testing.T) {
			previousEnabled, previousLimit, previousDuration := common.CriticalRateLimitEnable, common.CriticalRateLimitNum, common.CriticalRateLimitDuration
			common.CriticalRateLimitEnable, common.CriticalRateLimitNum, common.CriticalRateLimitDuration = true, 2, 60
			t.Cleanup(func() {
				common.CriticalRateLimitEnable, common.CriticalRateLimitNum, common.CriticalRateLimitDuration = previousEnabled, previousLimit, previousDuration
			})
			if backend == "redis" {
				useRateLimitMiniRedis(t)
			} else {
				previousRedisEnabled := common.RedisEnabled
				common.RedisEnabled = false
				t.Cleanup(func() { common.RedisEnabled = previousRedisEnabled })
			}
			router := gin.New()
			require.NoError(t, router.SetTrustedProxies(nil))
			ok := func(c *gin.Context) { c.Status(http.StatusNoContent) }
			router.GET("/api/usage/token/", TokenReadRateLimit(), ok)
			router.GET("/api/log/token", TokenReadRateLimit(), ok)
			router.POST("/api/user/login", PasswordLoginRateLimit(), ok)
			router.POST("/api/user/auth/refresh", CriticalRateLimit(), ok)
			request := func(method, path, peer string) int {
				r := httptest.NewRequest(method, path, nil)
				r.RemoteAddr = peer
				response := httptest.NewRecorder()
				router.ServeHTTP(response, r)
				return response.Code
			}
			const peer = "192.0.2.211:23456"
			assert.Equal(t, http.StatusNoContent, request(http.MethodGet, "/api/usage/token/", peer))
			assert.Equal(t, http.StatusNoContent, request(http.MethodGet, "/api/log/token", peer))
			assert.Equal(t, http.StatusTooManyRequests, request(http.MethodGet, "/api/usage/token/", peer))
			assert.Equal(t, http.StatusNoContent, request(http.MethodPost, "/api/user/login", peer))
			assert.Equal(t, http.StatusNoContent, request(http.MethodPost, "/api/user/auth/refresh", peer))
			assert.Equal(t, http.StatusTooManyRequests, request(http.MethodPost, "/api/user/login", peer))
			assert.Equal(t, http.StatusNoContent, request(http.MethodPost, "/api/user/login", "192.0.2.212:23456"))
		})
	}
}

func TestPasswordLoginLimitForSharedExit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	previousEnabled, previousLimit, previousDuration := common.CriticalRateLimitEnable, common.CriticalRateLimitNum, common.CriticalRateLimitDuration
	common.CriticalRateLimitEnable, common.CriticalRateLimitNum, common.CriticalRateLimitDuration = true, 20, 1200
	t.Cleanup(func() {
		common.CriticalRateLimitEnable, common.CriticalRateLimitNum, common.CriticalRateLimitDuration = previousEnabled, previousLimit, previousDuration
	})
	server, _ := useRateLimitMiniRedis(t)
	const shared = "192.0.2.30"
	const login = "/api/user/login"
	const reset = "/api/user/reset"
	t.Setenv("LOGIN_RATE_LIMIT_OVERRIDES", `{"192.0.2.30":30}`)
	router := gin.New()
	require.NoError(t, router.SetTrustedProxies([]string{"10.0.0.1"}))
	ok := func(c *gin.Context) { c.Status(http.StatusNoContent) }
	router.POST(login, PasswordLoginRateLimit(), ok)
	router.POST(reset, CriticalRateLimit(), ok)
	post := func(path, peer string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.RemoteAddr = peer + ":12345"
		req.Header.Set("X-Forwarded-For", shared)
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		return res
	}

	// A trusted hop and a direct client must use the same counter.
	for range 20 {
		require.Equal(t, http.StatusNoContent, post(login, "10.0.0.1").Code)
		require.Equal(t, http.StatusNoContent, post(reset, shared).Code)
	}
	assert.Equal(t, http.StatusTooManyRequests, post(reset, shared).Code)
	for range 10 {
		require.Equal(t, http.StatusNoContent, post(login, shared).Code)
	}
	server.FastForward(15 * time.Second)
	blocked := post(login, shared)
	assert.Equal(t, http.StatusTooManyRequests, blocked.Code)
	assert.Equal(t, "1185", blocked.Header().Get("Retry-After"))

	// A neighboring untrusted peer cannot select the override via headers.
	for range 20 {
		require.Equal(t, http.StatusNoContent, post(login, "192.0.2.31").Code)
	}
	assert.Equal(t, http.StatusTooManyRequests, post(login, "192.0.2.31").Code)
	assert.Equal(t, http.StatusTooManyRequests, post(reset, "192.0.2.31").Code)
	server.FastForward(1185 * time.Second)
	assert.Equal(t, http.StatusNoContent, post(login, shared).Code)
}

func TestInvalidPasswordLoginLimitKeepsCriticalBudget(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useRateLimitMiniRedis(t)
	previousEnabled, previousLimit := common.CriticalRateLimitEnable, common.CriticalRateLimitNum
	common.CriticalRateLimitEnable, common.CriticalRateLimitNum = true, 1
	t.Cleanup(func() {
		common.CriticalRateLimitEnable, common.CriticalRateLimitNum = previousEnabled, previousLimit
	})
	for i, raw := range []string{`{`, `{"192.0.2.0/24":30}`, `{"192.0.2.3":0}`, `{"192.0.2.4":30,"invalid":50}`} {
		t.Setenv("LOGIN_RATE_LIMIT_OVERRIDES", raw)
		router := gin.New()
		require.NoError(t, router.SetTrustedProxies(nil))
		ok := func(c *gin.Context) { c.Status(http.StatusNoContent) }
		router.GET("/critical", CriticalRateLimit(), ok)
		router.GET("/login", PasswordLoginRateLimit(), ok)
		peer := fmt.Sprintf("192.0.2.%d:12345", i+1)
		require.Equal(t, http.StatusNoContent, performRateLimitRequest(router, "/critical", peer).Code)
		assert.Equal(t, http.StatusTooManyRequests, performRateLimitRequest(router, "/login", peer).Code)
	}
}

func TestRedisUserRateLimiterUsesSharedFixedWindow(t *testing.T) {
	gin.SetMode(gin.TestMode)
	redisServer, _ := useRateLimitMiniRedis(t)

	router := gin.New()
	router.GET(
		"/limited",
		func(c *gin.Context) { c.Set("id", 42) },
		userRateLimitFactory(1, 23, "USER"),
		func(c *gin.Context) { c.Status(http.StatusNoContent) },
	)

	assert.Equal(t, http.StatusNoContent, performRateLimitRequest(router, "/limited", "192.0.2.20:12345").Code)
	assert.Equal(t, http.StatusTooManyRequests, performRateLimitRequest(router, "/limited", "198.51.100.20:12345").Code)

	key := redisUserRateLimitKey("USER", 42)
	assert.True(t, redisServer.Exists(key))
	assert.Equal(t, 23*time.Second, redisServer.TTL(key))
}

func TestRedisEmailVerificationRateLimiterPreservesResponseAndTTL(t *testing.T) {
	gin.SetMode(gin.TestMode)
	redisServer, _ := useRateLimitMiniRedis(t)

	router := gin.New()
	require.NoError(t, router.SetTrustedProxies(nil))
	router.GET("/verify", EmailVerificationRateLimit(), func(c *gin.Context) {
		c.Status(http.StatusNoContent)
	})

	remoteAddr := "192.0.2.30:12345"
	assert.Equal(t, http.StatusNoContent, performRateLimitRequest(router, "/verify", remoteAddr).Code)
	assert.Equal(t, http.StatusNoContent, performRateLimitRequest(router, "/verify", remoteAddr).Code)
	response := performRateLimitRequest(router, "/verify", remoteAddr)
	assert.Equal(t, http.StatusTooManyRequests, response.Code)
	assert.JSONEq(t, `{"success":false,"message":"Please wait 30 seconds before requesting another verification code.","message_key":"Please wait {{seconds}} seconds before requesting another verification code.","message_params":{"seconds":30}}`, response.Body.String())

	key := redisIPRateLimitKey(EmailVerificationRateLimitMark, "192.0.2.30")
	assert.True(t, redisServer.Exists(key))
	assert.Equal(t, time.Duration(EmailVerificationDuration)*time.Second, redisServer.TTL(key))
}

func TestRedisFixedWindowIsAtomicUnderConcurrency(t *testing.T) {
	redisServer, _ := useRateLimitMiniRedis(t)
	const (
		requestCount = 20
		maximumCount = 7
		duration     = int64(41)
	)
	key := redisIPRateLimitKey("CONCURRENT", "192.0.2.40")

	var allowedCount atomic.Int64
	errorsFound := make(chan error, requestCount)
	var waitGroup sync.WaitGroup
	waitGroup.Add(requestCount)
	for range requestCount {
		go func() {
			defer waitGroup.Done()
			allowed, _, _, err := redisFixedWindowTake(context.Background(), key, maximumCount, duration)
			if err != nil {
				errorsFound <- err
				return
			}
			if allowed {
				allowedCount.Add(1)
			}
		}()
	}
	waitGroup.Wait()
	close(errorsFound)
	for err := range errorsFound {
		require.NoError(t, err)
	}

	assert.Equal(t, int64(maximumCount), allowedCount.Load())
	count, err := redisServer.Get(key)
	require.NoError(t, err)
	assert.Equal(t, "20", count)
	assert.Equal(t, time.Duration(duration)*time.Second, redisServer.TTL(key))
}

func TestRedisFixedWindowResetsAtBoundary(t *testing.T) {
	redisServer, _ := useRateLimitMiniRedis(t)
	const duration = int64(10)
	key := redisIPRateLimitKey("BOUNDARY", "192.0.2.50")

	for range 2 {
		allowed, _, _, err := redisFixedWindowTake(context.Background(), key, 2, duration)
		require.NoError(t, err)
		assert.True(t, allowed)
	}
	allowed, _, _, err := redisFixedWindowTake(context.Background(), key, 2, duration)
	require.NoError(t, err)
	assert.False(t, allowed)

	// This reset is intentional fixed-window behavior. A client can consume one
	// full allowance immediately before and another immediately after a boundary.
	redisServer.FastForward(time.Duration(duration) * time.Second)
	for range 2 {
		allowed, _, _, err = redisFixedWindowTake(context.Background(), key, 2, duration)
		require.NoError(t, err)
		assert.True(t, allowed)
	}
}

func TestRedisFixedWindowRepairsCounterWithoutTTL(t *testing.T) {
	redisServer, _ := useRateLimitMiniRedis(t)
	const duration = int64(29)
	key := redisIPRateLimitKey("MISSING-TTL", "192.0.2.51")
	redisServer.Set(key, "5")

	allowed, count, ttl, err := redisFixedWindowTake(context.Background(), key, 3, duration)
	require.NoError(t, err)
	assert.False(t, allowed)
	assert.Equal(t, int64(6), count)
	assert.Equal(t, duration, ttl)
	assert.Equal(t, time.Duration(duration)*time.Second, redisServer.TTL(key))

	redisServer.FastForward(time.Duration(duration) * time.Second)
	assert.False(t, redisServer.Exists(key), "a recovered counter must not remain permanently rate-limited")
}

func TestRedisFailurePolicies(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_, redisClient := useRateLimitMiniRedis(t)
	require.NoError(t, redisClient.Close())

	router := gin.New()
	require.NoError(t, router.SetTrustedProxies(nil))
	router.GET("/ip", rateLimitFactory(1, 30, "FAIL-IP"), func(c *gin.Context) {
		c.Status(http.StatusNoContent)
	})
	router.GET(
		"/user",
		func(c *gin.Context) { c.Set("id", 7) },
		userRateLimitFactory(1, 30, "FAIL-USER"),
		func(c *gin.Context) { c.Status(http.StatusNoContent) },
	)
	router.GET("/email", EmailVerificationRateLimit(), func(c *gin.Context) {
		c.Status(http.StatusNoContent)
	})

	ipResponse := performRateLimitRequest(router, "/ip", "192.0.2.60:12345")
	assert.Equal(t, http.StatusInternalServerError, ipResponse.Code)
	assert.Empty(t, ipResponse.Body.String())
	userResponse := performRateLimitRequest(router, "/user", "192.0.2.61:12345")
	assert.Equal(t, http.StatusInternalServerError, userResponse.Code)
	assert.Empty(t, userResponse.Body.String())
	assert.Equal(t, http.StatusNoContent, performRateLimitRequest(router, "/email", "192.0.2.62:12345").Code)
}

func TestGlobalWebRateLimitCountsFrontendFilesInStaticBucket(t *testing.T) {
	gin.SetMode(gin.TestMode)
	previousWebEnable, previousWebNum, previousWebDuration := common.GlobalWebRateLimitEnable, common.GlobalWebRateLimitNum, common.GlobalWebRateLimitDuration
	previousStaticEnable, previousStaticNum, previousStaticDuration := common.GlobalStaticRateLimitEnable, common.GlobalStaticRateLimitNum, common.GlobalStaticRateLimitDuration
	t.Cleanup(func() {
		common.GlobalWebRateLimitEnable, common.GlobalWebRateLimitNum, common.GlobalWebRateLimitDuration = previousWebEnable, previousWebNum, previousWebDuration
		common.GlobalStaticRateLimitEnable, common.GlobalStaticRateLimitNum, common.GlobalStaticRateLimitDuration = previousStaticEnable, previousStaticNum, previousStaticDuration
	})
	common.GlobalWebRateLimitEnable, common.GlobalWebRateLimitNum, common.GlobalWebRateLimitDuration = true, 2, 41
	common.GlobalStaticRateLimitNum, common.GlobalStaticRateLimitDuration = 2, 43

	frontendDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(frontendDir, "static", "js"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(frontendDir, "static", "js", "app.js"), []byte("app"), 0o644))
	frontendFS := static.LocalFile(frontendDir, false)

	const clientIP = "192.0.2.70"
	const remoteAddr = clientIP + ":12345"

	t.Run("static limiter disabled by default", func(t *testing.T) {
		redisServer, _ := useRateLimitMiniRedis(t)
		common.GlobalStaticRateLimitEnable = false
		router := gin.New()
		require.NoError(t, router.SetTrustedProxies(nil))
		router.NoRoute(GlobalWebRateLimit(frontendFS), func(c *gin.Context) { c.Status(http.StatusNoContent) })

		for range 5 {
			assert.Equal(t, http.StatusNoContent, performRateLimitRequest(router, "/static/js/app.js", remoteAddr).Code)
		}
		assert.Equal(t, http.StatusNoContent, performRateLimitRequest(router, "/channels", remoteAddr).Code)
		assert.Equal(t, http.StatusNoContent, performRateLimitRequest(router, "/static/js/missing.js", remoteAddr).Code)
		pageResponse := performRateLimitRequest(router, "/channels", remoteAddr)
		assert.Equal(t, http.StatusTooManyRequests, pageResponse.Code)
		assert.Equal(t, "41", pageResponse.Header().Get("Retry-After"))

		webCount, err := redisServer.Get(redisIPRateLimitKey("GW", clientIP))
		require.NoError(t, err)
		assert.Equal(t, "3", webCount)
		assert.False(t, redisServer.Exists(redisIPRateLimitKey("GS", clientIP)))
	})

	t.Run("static limiter enabled uses its own bucket", func(t *testing.T) {
		redisServer, _ := useRateLimitMiniRedis(t)
		common.GlobalStaticRateLimitEnable = true
		router := gin.New()
		require.NoError(t, router.SetTrustedProxies(nil))
		router.NoRoute(GlobalWebRateLimit(frontendFS), func(c *gin.Context) { c.Status(http.StatusNoContent) })

		assert.Equal(t, http.StatusNoContent, performRateLimitRequest(router, "/static/js/app.js", remoteAddr).Code)
		assert.Equal(t, http.StatusNoContent, performRateLimitRequest(router, "/static/js/app.js", remoteAddr).Code)
		staticResponse := performRateLimitRequest(router, "/static/js/app.js", remoteAddr)
		assert.Equal(t, http.StatusTooManyRequests, staticResponse.Code)
		assert.Equal(t, "43", staticResponse.Header().Get("Retry-After"))
		assert.Equal(t, http.StatusNoContent, performRateLimitRequest(router, "/channels", remoteAddr).Code)

		staticCount, err := redisServer.Get(redisIPRateLimitKey("GS", clientIP))
		require.NoError(t, err)
		assert.Equal(t, "3", staticCount)
		webCount, err := redisServer.Get(redisIPRateLimitKey("GW", clientIP))
		require.NoError(t, err)
		assert.Equal(t, "1", webCount)
	})
}
