package main

import (
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"llm-api-gateway/internal/account"
)

// cmdAccounts prints the account directory's state (FR-14.8, T15).
//
// It exists for the same reason check-config does: deploy/verify.sh needs to know
// whether the deployment has a usable set of accounts and whether anybody is still
// on the password they were issued, and answering that by parsing users.json in shell
// would be a second implementation of rules this package already owns. Worse, shell
// parsing of a JSON file written by a program that is free to change its layout is a
// check that fails by silently reporting zeroes.
//
// It is read-only and starts nothing. -tsv emits "key<TAB>value" lines for the
// verification script; the default is a table for a person.
func cmdAccounts(args []string) error {
	fs := newFlagSet("accounts", args)
	var cf commonFlags
	addCommon(fs, &cf, false)
	tsv := fs.Bool("tsv", false, "emit key/value lines for scripts")
	if err := fs.Parse(args); err != nil {
		return err
	}

	// In -tsv mode stdout carries data and nothing else, so the log goes to stderr.
	// Otherwise a consumer has to strip log lines out of the values it is reading,
	// and a line that looks like data would be indistinguishable from a real one.
	logOut := io.Writer(os.Stdout)
	if *tsv {
		logOut = os.Stderr
	}
	log := newLoggerTo(logOut, cf.logFormat)
	cfg, err := loadConfig(cf, log)
	if err != nil {
		return err
	}
	store := account.New(account.DefaultPath(cfg.StateDir))
	if err := store.Load(); err != nil {
		return err
	}

	views := store.List()
	admins := 0
	active := 0
	disabled := 0
	pending := 0
	for _, v := range views {
		if v.Role == account.RoleAdmin && v.Status == account.StatusActive {
			admins++
		}
		if v.Status == account.StatusActive {
			active++
		} else {
			disabled++
		}
		if v.MustChangePassword {
			pending++
		}
	}

	if *tsv {
		out := map[string]string{
			"total":     fmt.Sprint(len(views)),
			"admins":    fmt.Sprint(admins),
			"active":    fmt.Sprint(active),
			"disabled":  fmt.Sprint(disabled),
			"pending":   fmt.Sprint(pending),
			"state_dir": cfg.StateDir,
		}
		// Sorted so a diff of two runs is readable; a map's iteration order is not.
		keys := make([]string, 0, len(out))
		for k := range out {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Printf("%s\t%s\n", k, out[k])
		}
		if names := accountNames(views); names != "" {
			fmt.Printf("names\t%s\n", names)
		}
		return nil
	}

	if len(views) == 0 {
		fmt.Println("no accounts; the management surface is reachable only by the admin token")
		return nil
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "USERNAME\tROLE\tSTATUS\tCREATED\tLAST LOGIN\tMUST CHANGE PASSWORD")
	for _, v := range views {
		last := "never"
		if v.LastLoginAt != nil {
			last = v.LastLoginAt.UTC().Format(time.RFC3339)
		}
		pending := "no"
		if v.MustChangePassword {
			// Said plainly because this is the state that means "the password this
			// account was issued is still the one in use", which is the closest thing
			// this build has to a default credential.
			pending = "YES — issued password still in use"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
			v.Username, v.Role, v.Status,
			v.CreatedAt.UTC().Format(time.RFC3339), last, pending)
	}
	_ = tw.Flush()
	fmt.Printf("\n%d account(s), %d active administrator(s), %d active, %d disabled, "+
		"%d on an issued password\n",
		len(views), admins, active, disabled, pending)
	return nil
}

// accountNames renders the roster for a verification log.
//
// Usernames are labels rather than credentials, and naming them is what makes a
// roster report worth reading: "1 admin" does not tell an operator which account to
// log in as. The audit stream records the same names for the same reason.
func accountNames(views []account.View) string {
	parts := make([]string, 0, len(views))
	for _, v := range views {
		part := fmt.Sprintf("%s(%s", v.Username, v.Role)
		if v.Status != account.StatusActive {
			part += ",disabled"
		}
		parts = append(parts, part+")")
	}
	return strings.Join(parts, ", ")
}
