package cache

import (
	"os"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gomodule/redigo/redis"
)

var (
	testRedisCache RedisCache
	testMiniRedis  *miniredis.Miniredis
)

func TestMain(m *testing.M) {
	s, err := miniredis.Run()
	if err != nil {
		panic(err)
	}
	testMiniRedis = s

	defer s.Close()

	pool := redis.Pool{
		MaxActive:   1000,
		MaxIdle:     50,
		IdleTimeout: 240 * time.Second,
		Dial: func() (redis.Conn, error) {
			return redis.Dial("tcp", s.Addr())
		},
	}

	testRedisCache.Conn = &pool
	testRedisCache.Prefix = "test_tjo:"

	defer testRedisCache.Conn.Close()

	os.Exit(m.Run())
}
