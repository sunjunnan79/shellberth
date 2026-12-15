package config

import (
	"fmt"
	"os"
	"strconv"
)

const (
	MaxCommand = 32 << 10
	MaxOutput  = 256 << 10
	MaxFile    = 1 << 20
)

// User 只保存登记表分配的执行身份，业务凭据不进入会话。
type User struct {
	ID       string
	UID, GID int
}

type Config struct {
	Addr    string
	Global  int
	PerUser int
	Rate    int
	Burst   int
}

func Load() (Config, error) {
	// 每个用户始终串行执行。
	c := Config{Addr: env("GATEWAY_ADDR", ":8080"), PerUser: 1}
	for _, setting := range []struct {
		name, fallback string
		dest           *int
	}{
		{"SHELLBERTH_GLOBAL_CONCURRENCY", "2", &c.Global},
		{"SHELLBERTH_BASH_PER_MINUTE", "10", &c.Rate},
		{"SHELLBERTH_BASH_BURST", "3", &c.Burst},
	} {
		value, err := strconv.Atoi(env(setting.name, setting.fallback))
		if err != nil || value < 1 || value > 10000 {
			return c, fmt.Errorf("%s 须为 1–10000 的整数", setting.name)
		}
		*setting.dest = value
	}
	return c, nil
}

func env(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}
