package main

import (
	"context"
	"fmt"
	"net/http"

	"github.com/urfave/cli/v3"

	"avairy/internal/control"
	"avairy/internal/operator"
	"avairy/internal/tui"
)

// tuiCommand groups the remote operator-console subcommands.
func tuiCommand() *cli.Command {
	return &cli.Command{
		Name:  "tui",
		Usage: "attach the operator console to a remote core",
		Commands: []*cli.Command{{
			Name:   "connect",
			Usage:  "attach the operator console (the same TUI) to a remote core",
			Flags:  tuiConnectFlags(),
			Action: runTUIConnect,
		}},
	}
}

// operatorConnFlags are the flags every operator-API client (the remote TUI, `avairy project`)
// uses to reach core.
func operatorConnFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{Name: "core", Usage: "core control API base URL (e.g. https://host:7700); or via --join"},
		&cli.StringFlag{Name: "token", Usage: "operator API bearer token (from core's startup output / TUI)"},
		&cli.StringFlag{Name: "ca", Usage: "PEM cert/CA to trust for an https core (self-signed/internal CA)"},
		&cli.BoolFlag{Name: "insecure", Usage: "skip TLS verification for an https core (DEV ONLY — exposes the channel to MITM)"},
		&cli.StringFlag{Name: "join", Usage: "operator-join string (core URL + CA + token or cert)"},
		&cli.StringFlag{Name: "join-file", Usage: "file with an operator-join (core's .avairy/operator-join, or one from `core add-operator`)"},
	}
}

// tuiConnectFlags adds the project to attach to.
func tuiConnectFlags() []cli.Flag {
	return append(operatorConnFlags(),
		&cli.StringFlag{Name: "project", Usage: "project to attach to (default: core's primary project)"},
	)
}

// operatorConn resolves core's URL, the operator token and an HTTP client (TLS trust + optional
// operator client cert) from the operatorConnFlags.
func operatorConn(cmd *cli.Command) (core, token string, httpClient *http.Client, err error) {
	core = cmd.String("core")
	token = cmd.String("token")
	caFile := cmd.String("ca")
	insecure := cmd.Bool("insecure")

	// A join supplies core URL + CA + credential. From `core add-operator` it carries an mTLS
	// client cert (the operator identity); the convenience .avairy/operator-join carries a token.
	var joinCA, clientCert, clientKey []byte
	if cmd.String("join") != "" || cmd.String("join-file") != "" {
		jb, err := control.ReadJoin(cmd.String("join"), cmd.String("join-file"))
		if err != nil {
			return "", "", nil, err
		}
		core = jb.Core
		joinCA = jb.CA
		if jb.Token != "" {
			token = jb.Token
		}
		clientCert, clientKey = jb.ClientCert, jb.ClientKey
	}
	if core == "" {
		return "", "", nil, fmt.Errorf("need --core (or --join/--join-file)")
	}

	// TLS trust + optional operator client cert (mTLS). A join's CA/cert take precedence, else
	// --ca / --insecure; a plain-http core needs none.
	httpClient = http.DefaultClient
	switch {
	case len(clientCert) > 0 || len(joinCA) > 0:
		c, err := control.TLSClientPEM(joinCA, insecure, clientCert, clientKey)
		if err != nil {
			return "", "", nil, fmt.Errorf("tls: %w", err)
		}
		httpClient = c
	case caFile != "" || insecure:
		c, err := control.TLSClient(caFile, insecure)
		if err != nil {
			return "", "", nil, fmt.Errorf("tls: %w", err)
		}
		httpClient = c
	}
	return core, token, httpClient, nil
}

func runTUIConnect(_ context.Context, cmd *cli.Command) error {
	core, token, httpClient, err := operatorConn(cmd)
	if err != nil {
		return err
	}
	// /project <id> in the console reconnects it to that project.
	api := operator.NewAPIClient(core, token, httpClient)
	proj := cmd.String("project")
	for {
		next, err := runTUIOn(core, token, proj, httpClient, api)
		if err != nil || next == "" {
			return err
		}
		proj = next
	}
}

// runTUIOn attaches the console to one project ("" → core's primary) until the operator quits or
// switches; it returns the project switched to.
func runTUIOn(core, token, proj string, httpClient *http.Client, api *operator.Client) (string, error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel() // ends this project's journal stream
	client, err := operator.ConnectProject(ctx, core, token, proj, httpClient)
	if err != nil {
		return "", fmt.Errorf("connect: %w", err)
	}
	deps := client.Deps()
	deps.Project = proj
	deps.Projects = func() []string {
		list, err := api.ListProjects()
		if err != nil {
			return nil
		}
		var ids []string
		for _, m := range list {
			if !m.Archived {
				ids = append(ids, m.ID)
			}
		}
		return ids
	}
	if proj == "" {
		deps.Project = "primary"
	}
	return tui.RunSwitch(deps)
}
