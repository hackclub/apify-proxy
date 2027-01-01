// Command keygen issues an API key for an account, or creates an encryption
// key for TOKEN_ENCRYPTION_KEY.
//
//	keygen -account "Example Robotics" -name laptop
//	keygen -encryption-key
package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/hackclub/apify-proxy/internal/store"
)

func main() {
	if err := run(os.Args[1:], os.Getenv, os.Stdout, os.Stderr); err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(os.Stderr, "keygen:", err)
		}
		os.Exit(1)
	}
}

func run(args []string, getenv func(string) string, out, info io.Writer) error {
	flags := flag.NewFlagSet("keygen", flag.ContinueOnError)
	flags.SetOutput(info)
	account := flags.String("account", "", "name of an existing account")
	name := flags.String("name", "", "label of the new key")
	encryption := flags.Bool("encryption-key", false, "print a random TOKEN_ENCRYPTION_KEY instead")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *encryption {
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			return err
		}
		_, err := fmt.Fprintln(out, base64.StdEncoding.EncodeToString(b))
		return err
	}
	if *account == "" || *name == "" {
		return errors.New("-account and -name are required")
	}
	url := getenv("DATABASE_URL")
	if url == "" {
		return errors.New("DATABASE_URL is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s, err := store.Open(ctx, url)
	if err != nil {
		return err
	}
	defer s.Close()
	accounts, err := s.Accounts(ctx)
	if err != nil {
		return err
	}
	for _, a := range accounts {
		if a.Name != *account {
			continue
		}
		_, plain, err := s.CreateAPIKey(ctx, a.ID, *name, nil)
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintln(info, "Store this key now. It cannot be shown again.")
		_, err = fmt.Fprintln(out, plain)
		return err
	}
	return fmt.Errorf("there is no account named %q; create it on the admin site", *account)
}
