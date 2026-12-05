package main

import (
	"flag"
	"fmt"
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
// The value is read from stdin when -value is "-", so it never lands in argv
// (where `ps` would show it) or in shell history.
func cmdSetkey(args []string) error {
	fs := flag.NewFlagSet("setkey", flag.ExitOnError)
	var cf commonFlags
	addCommon(fs, &cf, true)
	action := fs.String("action", "set", "set|list|delete")
	source := fs.String("source", "", "source id (required)")
	name := fs.String("name", "", "credential name (required for set/delete)")
	value := fs.String("value", "", "credential value, or - to read stdin")
	if err := fs.Parse(args); err != nil {
		return err
	}

	log := newLogger(cf.logFormat)
	cfg, err := loadConfig(cf, log)
	if err != nil {
		return err
	}
	if *source == "" {
		return fmt.Errorf("-source is required")
	}
	if !sourceExists(cfg, *source) {
		return fmt.Errorf("unknown source %q", *source)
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
			v := store.Get(n)
			fmt.Printf("%-32s %s\n", n, upstream.Mask(v))
		}
		return nil

	case "delete":
		if *name == "" {
			return fmt.Errorf("-name is required for delete")
		}
		if store.Get(*name) == "" {
			return fmt.Errorf("no credential named %q", *name)
		}
		if err := store.Delete(*name); err != nil {
			return err
		}
		fmt.Printf("delete: %s ok\n", *name)
		return nil

	case "set":
		if *name == "" {
			return fmt.Errorf("-name is required for set")
		}
		secret := *value
		if secret == "-" {
			data, err := readAllStdin()
			if err != nil {
				return err
			}
			secret = strings.TrimRight(string(data), "\r\n")
		}
		if strings.TrimSpace(secret) == "" {
			return fmt.Errorf("refusing to store an empty credential")
		}
		if err := store.Set(*name, secret); err != nil {
			return err
		}
		// Confirm without echoing the value: the operator already has it, and
		// printing it again would put it in the terminal scrollback and any
		// captured log.
		fmt.Printf("set: %s (%s) ok\n", *name, upstream.Mask(secret))
		return nil

	default:
		return fmt.Errorf("unknown action %q (set|list|delete)", *action)
	}
}

func sourceExists(cfg config.Config, id string) bool {
	for _, s := range cfg.Sources {
		if s.ID == id {
			return true
		}
	}
	return false
}

func readAllStdin() ([]byte, error) {
	var buf strings.Builder
	data := make([]byte, 4096)
	for {
		n, err := os.Stdin.Read(data)
		if n > 0 {
			buf.Write(data[:n])
		}
		if err != nil {
			if err.Error() == "EOF" {
				break
			}
			return nil, err
		}
	}
	return []byte(buf.String()), nil
}
