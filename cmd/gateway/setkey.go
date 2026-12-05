package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"llm-api-gateway/internal/config"
	"llm-api-gateway/internal/secretstore"
	"llm-api-gateway/internal/upstream"
)

// cmdSetkey manages the encrypted credential store from the command line
// (D23).
//
// The console can do the same thing; this exists because the first credential
// has to come from somewhere, and a fresh deployment has no console session
// yet. It is also the scriptable path for rotating a key without a browser.
//
// One source owns exactly one credential (D24), so -name is optional: it
// defaults to the source id, which is what the config and the console use.
//
// The value is read from stdin when -value is "-", so it never lands in argv
// (where `ps` would show it) or in shell history.
func cmdSetkey(args []string) error {
	fs := flag.NewFlagSet("setkey", flag.ExitOnError)
	var cf commonFlags
	addCommon(fs, &cf, true)
	action := fs.String("action", "set", "set|list|rename|delete")
	source := fs.String("source", "", "source id (required except for list)")
	name := fs.String("name", "", "credential name (defaults to the source id)")
	newName := fs.String("new-name", "", "new credential name (rename only)")
	value := fs.String("value", "", "credential value, or - to read stdin")
	if err := fs.Parse(args); err != nil {
		return err
	}

	log := newLogger(cf.logFormat)
	cfg, err := loadConfig(cf, log)
	if err != nil {
		return err
	}

	store, err := secretstore.Open(cfg.StateDir)
	if err != nil {
		return err
	}

	switch *action {
	case "list":
		names := store.Names()
		if len(names) == 0 {
			fmt.Println("no credentials stored yet")
			return nil
		}
		sort.Strings(names)
		for _, n := range names {
			fmt.Printf("%-32s %s\n", n, upstream.Mask(store.Get(n)))
		}
		return nil

	case "rename":
		if *source == "" {
			return fmt.Errorf("-source is required for rename")
		}
		if *newName == "" {
			return fmt.Errorf("-new-name is required for rename")
		}
		old := credentialName(*source, *name)
		if err := store.Rename(old, *newName); err != nil {
			return err
		}
		fmt.Printf("rename: %s -> %s ok\n", old, *newName)
		return nil

	case "delete":
		if *source == "" {
			return fmt.Errorf("-source is required for delete")
		}
		if !sourceExists(cfg, *source) {
			return fmt.Errorf("unknown source %q", *source)
		}
		key := credentialName(*source, *name)
		if store.Get(key) == "" {
			return fmt.Errorf("no credential named %q", key)
		}
		if err := store.Delete(key); err != nil {
			return err
		}
		fmt.Printf("delete: %s ok\n", key)
		return nil

	case "set":
		if *source == "" {
			return fmt.Errorf("-source is required for set")
		}
		if !sourceExists(cfg, *source) {
			return fmt.Errorf("unknown source %q", *source)
		}
		secret := *value
		if secret == "-" {
			data, err := io.ReadAll(os.Stdin)
			if err != nil {
				return fmt.Errorf("read stdin: %w", err)
			}
			secret = strings.TrimRight(string(data), "\r\n")
		}
		if strings.TrimSpace(secret) == "" {
			return fmt.Errorf("refusing to store an empty credential")
		}
		key := credentialName(*source, *name)
		if err := store.Set(key, secret); err != nil {
			return err
		}
		// Confirm without echoing the value: the operator already has it, and
		// printing it again would put it in the terminal scrollback and any
		// captured log.
		fmt.Printf("set: %s (%s) ok\n", key, upstream.Mask(secret))
		return nil

	default:
		return fmt.Errorf("unknown action %q (set|list|rename|delete)", *action)
	}
}

// credentialName resolves the store key for a source: the explicit -name when
// given, otherwise the source id (D24).
func credentialName(source, name string) string {
	if name != "" {
		return name
	}
	return source
}

func sourceExists(cfg config.Config, id string) bool {
	for _, s := range cfg.Sources {
		if s.ID == id {
			return true
		}
	}
	return false
}
