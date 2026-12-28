// Package config reads the server configuration from the environment.
package config

import (
	"fmt"
	"os"
	"strconv"
)

type Config struct {
	Listen        string // address to listen on
	DownloadDir   string // where finished files go
	DataDir       string // where state files live
	Password      string // optional web UI password
	MaxConcurrent int    // initial "downloads at once" setting
	Connections   int    // initial default connections per download
}

func FromEnv() (Config, error) {
	c := Config{
		Listen:      env("GOGETIT_LISTEN", ":8080"),
		DownloadDir: env("GOGETIT_DOWNLOAD_DIR", "./downloads"),
		DataDir:     env("GOGETIT_DATA_DIR", "./data"),
		Password:    os.Getenv("GOGETIT_PASSWORD"),
	}
	var err error
	if c.MaxConcurrent, err = envInt("GOGETIT_MAX_CONCURRENT", 3, 1, 20); err != nil {
		return c, err
	}
	if c.Connections, err = envInt("GOGETIT_CONNECTIONS", 1, 1, 16); err != nil {
		return c, err
	}
	return c, nil
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(key string, def, lo, hi int) (int, error) {
	v := os.Getenv(key)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < lo || n > hi {
		return 0, fmt.Errorf("%s must be a number between %d and %d, got %q", key, lo, hi, v)
	}
	return n, nil
}
