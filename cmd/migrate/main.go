// Command migrate brings the database in DATABASE_URL up to date.
package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/hackclub/apify-proxy/internal/store"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "migrate:", err)
		os.Exit(1)
	}
}

func run() error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		return fmt.Errorf("DATABASE_URL is required")
	}
	s, err := store.Open(ctx, url)
	if err != nil {
		return err
	}
	defer s.Close()
	applied, err := s.Migrate(ctx)
	if err != nil {
		return err
	}
	for _, v := range applied {
		fmt.Println("applied", v)
	}
	if len(applied) == 0 {
		fmt.Println("the database is up to date")
	}
	return nil
}
