package main

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"os"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/urfave/cli/v3"

	"avairy/internal/control"
	"avairy/internal/operator"
	"avairy/internal/project"
)

// withAccess runs fn against operator access management: the remote core named by the connection
// flags; else the core running in this workspace (via its local operator-join); else — no core
// running — the registry in .avairy directly. offlineBase is the https URL invite links point at
// when no core runs ("" → invites refused).
func withAccess(cmd *cli.Command, offlineBase string, fn func(operator.AccessAPI) error) error {
	explicit := cmd.String("core") != "" || cmd.String("join") != "" || cmd.String("join-file") != ""
	if !explicit {
		if _, err := os.Stat(localOperatorJoin); err != nil {
			return withLocalAccess(offlineBase, fn)
		}
		if err := cmd.Set("join-file", localOperatorJoin); err != nil {
			return err
		}
	}
	core, token, httpClient, err := operatorConn(cmd)
	if err != nil {
		return err
	}
	client := operator.NewAPIClient(core, token, httpClient)
	if !explicit {
		if _, err := client.ListOperators(); isDialError(err) {
			return withLocalAccess(offlineBase, fn)
		}
	}
	return fn(client)
}

func withLocalAccess(offlineBase string, fn func(operator.AccessAPI) error) error {
	if err := control.EnsureStateDir(project.StateDirName); err != nil {
		return err
	}
	reg, err := control.OpenOperatorRegistry(project.StateDirName)
	if err != nil {
		return err
	}
	cj := openCoreJournal()
	if cj != nil {
		defer cj.Close()
	}
	a := operator.NewAccess(reg, logOf(cj))
	if offlineBase != "" {
		a.EnableInvites(nil, offlineBase)
	}
	return fn(a)
}

// offlineInviteBase is the link base for invites made while core isn't running, from --advertise.
func offlineInviteBase(cmd *cli.Command) string {
	if cmd.String("advertise") == "" {
		return ""
	}
	return "https://" + net.JoinHostPort(cmd.String("advertise"), cmd.String("advertise-port"))
}

// inviteCommand (`avairy core invite`) creates a one-time link that installs an operator client
// cert in a browser: the link holder downloads a fresh cert + core's CA, and from then on opens the
// console without a token. The link works until its cert is first used, or until it expires.
func inviteCommand() *cli.Command {
	return &cli.Command{
		Name:  "invite",
		Usage: "create a one-time link that installs an operator certificate in a browser",
		Description: "Run it in the workspace root while core runs (with --tls-auto); send the printed link to the\n" +
			"person (or open it yourself). It stays valid until its certificate is first used or it expires.\n" +
			"List and revoke with `avairy core operators`.",
		Flags: append(operatorConnFlags(),
			&cli.StringFlag{Name: "name", Required: true, Usage: "operator identity the certificate carries (e.g. alice-laptop)"},
			&cli.DurationFlag{Name: "expires", Value: operator.DefaultInviteTTL, Usage: "how long the link stays open"},
			&cli.StringFlag{Name: "role", Usage: "default role: none, viewer, operator or admin (default: operator for a new user; an existing user keeps theirs)"},
			&cli.StringSliceFlag{Name: "grant", Usage: "role in one project, as <project>=<role> (repeatable); overrides --role there"},
			&cli.StringFlag{Name: "advertise", Usage: "core isn't running: host the link points at (core's --advertise)"},
			&cli.StringFlag{Name: "advertise-port", Value: defaultPort, Usage: "core isn't running: port the link points at"},
		),
		Action: func(_ context.Context, cmd *cli.Command) error {
			return withAccess(cmd, offlineInviteBase(cmd), func(a operator.AccessAPI) error {
				grants, err := parseGrants(cmd.StringSlice("grant"))
				if err != nil {
					return err
				}
				res, err := a.InviteOperator(operator.InviteRequest{Name: cmd.String("name"), Expires: cmd.Duration("expires").String(), Role: cmd.String("role"), Grants: grants})
				if _, local := a.(*operator.Access); local && errors.Is(err, operator.ErrInvitesOff) {
					return errors.New("no core is running in this workspace — start it (`avairy core run --tls-auto --advertise <host> …`) and invite again, or pass --advertise <host> to create the link now")
				}
				if err != nil {
					return err
				}
				fmt.Printf("invite %s for %s, open until %s:\n\n  %s\n\n", res.ID, res.Name, res.Expires.Local().Format(time.RFC1123), res.URL)
				fmt.Println("It works once: the link dies when its certificate is first used. Revoke with `avairy core operators revoke " + res.ID + "`.")
				return nil
			})
		},
	}
}

// operatorsCommand (`avairy core operators`) lists and revokes operator certs and invites.
func operatorsCommand() *cli.Command {
	return &cli.Command{
		Name:  "operators",
		Usage: "list or revoke operator certificates and invite links",
		Commands: []*cli.Command{
			{
				Name: "list", Aliases: []string{"ls"}, Usage: "list issued certificates and invite links",
				Flags: operatorConnFlags(),
				Action: func(_ context.Context, cmd *cli.Command) error {
					return withAccess(cmd, "", listOperators)
				},
			},
			{
				Name: "role", Usage: "set a user's default role (none, viewer, operator, admin)", ArgsUsage: "<name> <role>",
				Flags: operatorConnFlags(),
				Action: func(_ context.Context, cmd *cli.Command) error {
					if cmd.Args().Len() != 2 {
						return fmt.Errorf("expected <name> <role>")
					}
					return withAccess(cmd, "", func(a operator.AccessAPI) error {
						return a.SetOperatorRole(cmd.Args().Get(0), cmd.Args().Get(1))
					})
				},
			},
			{
				Name: "grant", Usage: "set a user's role in one project (overrides their default there)", ArgsUsage: "<name> <project> <role>",
				Flags: operatorConnFlags(),
				Action: func(_ context.Context, cmd *cli.Command) error {
					if cmd.Args().Len() != 3 {
						return fmt.Errorf("expected <name> <project> <role>")
					}
					return withAccess(cmd, "", func(a operator.AccessAPI) error {
						return a.GrantOperator(cmd.Args().Get(0), cmd.Args().Get(1), cmd.Args().Get(2))
					})
				},
			},
			{
				Name: "ungrant", Usage: "drop a user's role in one project (back to their default)", ArgsUsage: "<name> <project>",
				Flags: operatorConnFlags(),
				Action: func(_ context.Context, cmd *cli.Command) error {
					if cmd.Args().Len() != 2 {
						return fmt.Errorf("expected <name> <project>")
					}
					return withAccess(cmd, "", func(a operator.AccessAPI) error {
						return a.GrantOperator(cmd.Args().Get(0), cmd.Args().Get(1), "")
					})
				},
			},
			{
				Name: "revoke", Usage: "revoke by operator name (all its certs and open invites), cert serial, or invite id", ArgsUsage: "<name|serial|invite-id>",
				Flags: operatorConnFlags(),
				Action: func(_ context.Context, cmd *cli.Command) error {
					if cmd.Args().Len() != 1 {
						return fmt.Errorf("expected exactly one name, serial or invite id")
					}
					return withAccess(cmd, "", func(a operator.AccessAPI) error {
						out, err := a.RevokeOperator(cmd.Args().First())
						if err != nil {
							return err
						}
						for _, s := range out {
							fmt.Println("revoked", s)
						}
						return nil
					})
				},
			},
		},
		Action: func(_ context.Context, cmd *cli.Command) error {
			return withAccess(cmd, "", listOperators)
		},
		Flags: operatorConnFlags(),
	}
}

func listOperators(a operator.AccessAPI) error {
	l, err := a.ListOperators()
	if err != nil {
		return err
	}
	when := func(t *time.Time) string {
		if t == nil {
			return "-"
		}
		return t.Local().Format("2006-01-02 15:04")
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "USERS")
	fmt.Fprintln(tw, "NAME\tROLE\tPROJECTS")
	names := make([]string, 0, len(l.Users))
	for n := range l.Users {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		u := l.Users[n]
		fmt.Fprintf(tw, "%s\t%s\t%s\n", n, u.Role, formatGrants(u.Projects))
	}
	fmt.Fprintln(tw, "\t\t")
	fmt.Fprintln(tw, "CERTIFICATES")
	fmt.Fprintln(tw, "NAME\tSERIAL\tSOURCE\tSTATE\tCREATED\tEXPIRES\tLAST SEEN")
	for _, c := range l.Certs {
		state := "valid"
		switch {
		case c.Revoked:
			state = "revoked"
		case l.Now.After(c.Expires):
			state = "expired"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", c.Name, c.Serial, c.Source, state, when(&c.Created), when(&c.Expires), when(c.LastSeen))
	}
	fmt.Fprintln(tw, "\t\t\t\t\t\t")
	fmt.Fprintln(tw, "INVITES")
	fmt.Fprintln(tw, "ID\tNAME\tSTATE\tROLE\tCREATED\tEXPIRES\tUSED")
	for _, i := range l.Invites {
		role := i.Role
		if g := formatGrants(i.Grants); g != "-" {
			role = strings.TrimSpace(role + " " + g)
		}
		if role == "" {
			role = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", i.ID, i.Name, i.State, role, when(&i.Created), when(&i.Expires), when(i.UsedAt))
	}
	return tw.Flush()
}

// parseGrants reads repeated --grant <project>=<role> values.
func parseGrants(vals []string) (map[string]string, error) {
	if len(vals) == 0 {
		return nil, nil
	}
	out := map[string]string{}
	for _, v := range vals {
		p, r, ok := strings.Cut(v, "=")
		if !ok || p == "" || r == "" {
			return nil, fmt.Errorf("--grant %q: want <project>=<role>", v)
		}
		out[p] = r
	}
	return out, nil
}

func formatGrants(g map[string]string) string {
	if len(g) == 0 {
		return "-"
	}
	parts := make([]string, 0, len(g))
	for p, r := range g {
		parts = append(parts, p+"="+r)
	}
	sort.Strings(parts)
	return strings.Join(parts, " ")
}

// addOperatorCommand (`avairy core add-operator`) mints ONE operator client cert and emits it in
// both forms a console can use: a password-protected .p12 to import into a browser / OS keychain,
// and a join bundle (CA + cert + key) so `avairy tui connect --join-file <file>` authenticates by
// mTLS. The cert is recorded with core so it can be revoked. Run on the core host. (For a browser,
// `avairy core invite` is simpler: it hands over the cert through a one-time link.)
func addOperatorCommand() *cli.Command {
	return &cli.Command{
		Name:  "add-operator",
		Usage: "mint an operator certificate (.p12 for the browser + join for `tui connect`)",
		Flags: append(operatorConnFlags(),
			&cli.StringFlag{Name: "name", Value: "operator", Usage: "operator identity embedded in the cert"},
			&cli.StringFlag{Name: "advertise", Required: true, Usage: "core host/IP the console will dial (must match core's --advertise / cert SAN)"},
			&cli.StringFlag{Name: "advertise-port", Value: defaultPort, Usage: "core port the console will dial"},
			&cli.StringFlag{Name: "dir", Value: ".avairy", Usage: "directory holding the CA (ca.crt/ca.key)"},
			&cli.StringFlag{Name: "p12", Value: "operator.p12", Usage: "output PKCS#12 file to import into the browser"},
			&cli.StringFlag{Name: "out-join", Value: "operator.join", Usage: "output join bundle for `avairy tui connect --join-file`"},
			&cli.StringFlag{Name: "password", Usage: "PKCS#12 password (default: random, printed)"},
			&cli.StringFlag{Name: "role", Usage: "default role: none, viewer, operator or admin (default: operator for a new user; an existing user keeps theirs)"},
		),
		Action: func(_ context.Context, cmd *cli.Command) error {
			coreURL := "https://" + net.JoinHostPort(cmd.String("advertise"), cmd.String("advertise-port"))
			ca, err := control.EnsureCA(cmd.String("dir"))
			if err != nil {
				return fmt.Errorf("ca: %w", err)
			}
			name := cmd.String("name")
			pw := cmd.String("password")
			if pw == "" {
				pw = operator.RandomToken()[:16]
			}
			cert, key, err := ca.OperatorCert(name, control.OperatorCertValidity)
			if err != nil {
				return err
			}
			p12, err := control.EncodeOperatorP12(ca, cert, key, pw)
			if err != nil {
				return err
			}
			if err := os.WriteFile(cmd.String("p12"), p12, 0o600); err != nil {
				return fmt.Errorf("write p12: %w", err)
			}
			fmt.Printf("wrote %s (password: %s) — import into your browser/OS keychain, then open the console with NO ?token=\n", cmd.String("p12"), pw)
			keyDER, err := x509.MarshalECPrivateKey(key)
			if err != nil {
				return err
			}
			certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
			keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
			join := control.EncodeJoin(control.JoinBundle{Core: coreURL, CA: ca.CertPEM(), ClientCert: certPEM, ClientKey: keyPEM})
			if err := os.WriteFile(cmd.String("out-join"), []byte(join), 0o600); err != nil {
				return fmt.Errorf("write join: %w", err)
			}
			fmt.Printf("wrote %s — attach with: avairy tui connect --join-file %s\n", cmd.String("out-join"), cmd.String("out-join"))
			if err := withAccess(cmd, "", func(a operator.AccessAPI) error {
				return a.RegisterOperatorCert(name, control.SerialHex(cert), cert.NotAfter, cmd.String("role"))
			}); err != nil {
				fmt.Fprintln(os.Stderr, "avairy: warning: couldn't record the cert with core (it works, but can't be revoked by name):", err)
			}
			return nil
		},
	}
}
