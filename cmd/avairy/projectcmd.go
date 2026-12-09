package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/urfave/cli/v3"

	"avairy/internal/control"
	"avairy/internal/operator"
	"avairy/internal/project"
)

// localOperatorJoin is the operator-join core writes for consoles/CLIs on its own machine.
var localOperatorJoin = filepath.Join(project.StateDirName, "operator-join")

// projectAPI is the project lifecycle, served either by a running core (*operator.Client) or, when
// none runs in this workspace, directly on its registry (*operator.Services).
type projectAPI interface {
	ListProjects() ([]project.Meta, error)
	CreateProject(ctx context.Context, spec project.Spec) (project.Meta, error)
	UpdateProject(id string, p project.Patch) (project.Meta, error)
	ArchiveProject(id string) (project.Meta, error)
	UnarchiveProject(id string) (project.Meta, error)
	DeleteProject(id string, purgeDir, force bool) error
	AttachProject(id, agentID string) error
	ExportProject(ctx context.Context, id string, w io.Writer) error
	DetachProject(id, agentID string) error
}

// projectCommand manages the projects a running core hosts (PROPOSAL-MULTI-PROJECT.md §9) through
// the operator API, so it works against a local or a remote core alike.
func projectCommand() *cli.Command {
	return &cli.Command{
		Name:  "project",
		Usage: "create, edit, archive or delete the projects a core runs",
		Description: "Run it in the workspace root (the dir holding .avairy and the project dirs). It talks to\n" +
			"the core running there; if none runs, it edits the workspace directly. Pass --core/--join/\n" +
			"--join-file to manage a remote core instead.",
		Commands: []*cli.Command{
			{
				Name: "list", Aliases: []string{"ls"}, Usage: "list projects",
				Flags: operatorConnFlags(),
				Action: func(_ context.Context, cmd *cli.Command) error {
					return withProjectClient(cmd, listProjects)
				},
			},
			{
				Name: "create", Usage: "register a project: --init, --clone, --path, or adopt an existing <root>/<id>", ArgsUsage: "<id>",
				Flags: append(operatorConnFlags(),
					&cli.StringFlag{Name: "name", Usage: "display name (editable later)"},
					&cli.StringFlag{Name: "description", Usage: "brief handed to the project's agent sessions"},
					&cli.BoolFlag{Name: "init", Usage: "create <root>/<id> as an empty git repo"},
					&cli.StringFlag{Name: "clone", Usage: "git clone this URL into <root>/<id> (with core's own git credentials)"},
					&cli.StringFlag{Name: "owner", Usage: "no dir on core: this node holds the repo (it joins with --project <id> --own-repos); core keeps only the synced hub"},
					&cli.StringFlag{Name: "path", Usage: "use this existing dir outside the workspace (on the core machine; relative paths resolve against this shell's dir)"},
					&cli.BoolFlag{Name: "no-import", Usage: "start empty even if the dir holds history from a core that ran there (its .avairy); by default that history is copied in"},
				),
				Action: func(_ context.Context, cmd *cli.Command) error {
					return withProjectClient(cmd, createProject)
				},
			},
			{
				Name: "set", Usage: "edit a project's display name or description", ArgsUsage: "<id>",
				Flags: append(operatorConnFlags(),
					&cli.StringFlag{Name: "name", Usage: "new display name"},
					&cli.StringFlag{Name: "description", Usage: "new description"},
					&cli.StringFlag{Name: "owner", Usage: "hand a node-owned project's repo to another node"},
				),
				Action: func(_ context.Context, cmd *cli.Command) error {
					return withProjectClient(cmd, setProject)
				},
			},
			{
				Name: "archive", Usage: "make a project read-only (reversible)", ArgsUsage: "<id>",
				Flags: operatorConnFlags(),
				Action: func(_ context.Context, cmd *cli.Command) error {
					return withProjectClient(cmd, archiveProject)
				},
			},
			{
				Name: "unarchive", Usage: "make an archived project active again", ArgsUsage: "<id>",
				Flags: operatorConnFlags(),
				Action: func(_ context.Context, cmd *cli.Command) error {
					return withProjectClient(cmd, unarchiveProject)
				},
			},
			{
				Name: "export", Usage: "save a project as a .tar.gz: its state (journal, board, notes, hub) plus a git bundle of its repo", ArgsUsage: "<id> [file]",
				Flags: operatorConnFlags(),
				Action: func(_ context.Context, cmd *cli.Command) error {
					return withProjectClient(cmd, exportProject)
				},
			},
			{
				Name: "attach", Usage: "attach a node's agent to a project (the node starts a session for it)", ArgsUsage: "<id> <node>",
				Flags: operatorConnFlags(),
				Action: func(_ context.Context, cmd *cli.Command) error {
					return withProjectClient(cmd, attachProject)
				},
			},
			{
				Name: "detach", Usage: "detach a node's agent from a project (the node stops that session; its dir is kept)", ArgsUsage: "<id> <node>",
				Flags: operatorConnFlags(),
				Action: func(_ context.Context, cmd *cli.Command) error {
					return withProjectClient(cmd, detachProject)
				},
			},
			{
				Name: "delete", Usage: "permanently delete an archived project's state (its dir is kept)", ArgsUsage: "<id>",
				Flags: append(operatorConnFlags(),
					&cli.BoolFlag{Name: "purge-dir", Usage: "also delete the project dir <root>/<id> (never an external --path dir); refused if it has uncommitted changes or commits no remote has"},
					&cli.BoolFlag{Name: "force", Usage: "with --purge-dir: delete the dir even if it has unsaved work"},
					&cli.BoolFlag{Name: "yes", Usage: "skip the confirmation prompt"},
				),
				Action: func(_ context.Context, cmd *cli.Command) error {
					return withProjectClient(cmd, deleteProject)
				},
			},
		},
	}
}

// withProjectClient runs fn against the right project API: the remote core named by the connection
// flags; else the core running in this workspace (via its local operator-join); else — no core
// reachable — the workspace's registry directly.
func withProjectClient(cmd *cli.Command, fn func(*cli.Command, projectAPI) error) error {
	explicit := cmd.String("core") != "" || cmd.String("join") != "" || cmd.String("join-file") != ""
	if !explicit {
		if _, err := os.Stat(localOperatorJoin); err != nil {
			return withLocalProjects(cmd, fn)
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
		// The local join may be stale (core stopped): probe once and fall back to the registry.
		if _, err := client.ListProjects(); isDialError(err) {
			return withLocalProjects(cmd, fn)
		}
	}
	return fn(cmd, client)
}

// withLocalProjects runs fn directly on the registry of the workspace rooted at the current dir.
func withLocalProjects(cmd *cli.Command, fn func(*cli.Command, projectAPI) error) error {
	if err := control.EnsureStateDir(project.StateDirName); err != nil {
		return err
	}
	store, err := project.Open(".")
	if err != nil {
		return err
	}
	cj := openCoreJournal() // record lifecycle changes in the core journal, as a running core would
	if cj != nil {
		defer cj.Close()
	}
	return fn(cmd, &operator.Services{Projects: store, CoreJournal: logOf(cj)})
}

// isDialError reports whether err means nothing is listening (as opposed to an API error).
func isDialError(err error) bool {
	var opErr *net.OpError
	return errors.As(err, &opErr) && opErr.Op == "dial"
}

// projectID returns the single <id> argument.
func projectID(cmd *cli.Command) (string, error) {
	if cmd.Args().Len() != 1 {
		return "", fmt.Errorf("expected exactly one project id")
	}
	return cmd.Args().First(), nil
}

func listProjects(_ *cli.Command, c projectAPI) error {
	list, err := c.ListProjects()
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tSTATE\tDIR\tCREATED")
	for _, m := range list {
		state := "active"
		if m.Archived {
			state = "archived"
		}
		ws := m.Path
		switch {
		case m.Owner != "":
			ws = "(on node " + m.Owner + ")"
		case ws == "":
			ws = "./" + m.ID
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", m.ID, m.DisplayName(), state, ws, m.Created.Local().Format("2006-01-02 15:04"))
	}
	return tw.Flush()
}

func createProject(cmd *cli.Command, c projectAPI) error {
	id, err := projectID(cmd)
	if err != nil {
		return err
	}
	if !project.ValidID(id) {
		return project.ErrInvalidID
	}
	path := cmd.String("path")
	if path != "" && !filepath.IsAbs(path) {
		if path, err = filepath.Abs(path); err != nil {
			return err
		}
	}
	m, err := c.CreateProject(context.Background(), project.Spec{
		ID: id, Name: cmd.String("name"), Description: cmd.String("description"),
		Init: cmd.Bool("init"), Clone: cmd.String("clone"), Path: path, Owner: cmd.String("owner"),
		NoImport: cmd.Bool("no-import"),
	})
	if err != nil {
		return err
	}
	fmt.Printf("created project %s\n", m.ID)
	if m.ImportedFrom != "" {
		fmt.Printf("imported its history from %s (copied; the original is untouched)\n", m.ImportedFrom)
		fmt.Println("nodes that joined the core which ran there need to join this core again (`avairy core add-node`)")
	}
	return nil
}

func setProject(cmd *cli.Command, c projectAPI) error {
	id, err := projectID(cmd)
	if err != nil {
		return err
	}
	var p project.Patch
	if cmd.IsSet("name") {
		p.Name = ref(cmd.String("name"))
	}
	if cmd.IsSet("description") {
		p.Description = ref(cmd.String("description"))
	}
	if cmd.IsSet("owner") {
		p.Owner = ref(cmd.String("owner"))
	}
	if p.Name == nil && p.Description == nil && p.Owner == nil {
		return fmt.Errorf("nothing to change: pass --name, --description and/or --owner")
	}
	if _, err := c.UpdateProject(id, p); err != nil {
		return err
	}
	fmt.Printf("updated project %s\n", id)
	return nil
}

func archiveProject(cmd *cli.Command, c projectAPI) error {
	id, err := projectID(cmd)
	if err != nil {
		return err
	}
	if _, err := c.ArchiveProject(id); err != nil {
		return err
	}
	fmt.Printf("archived project %s (undo with: avairy project unarchive %s)\n", id, id)
	return nil
}

func unarchiveProject(cmd *cli.Command, c projectAPI) error {
	id, err := projectID(cmd)
	if err != nil {
		return err
	}
	if _, err := c.UnarchiveProject(id); err != nil {
		return err
	}
	fmt.Printf("unarchived project %s\n", id)
	return nil
}

func deleteProject(cmd *cli.Command, c projectAPI) error {
	id, err := projectID(cmd)
	if err != nil {
		return err
	}
	purge := cmd.Bool("purge-dir")
	if !cmd.Bool("yes") {
		what := "its dir is kept"
		if purge {
			what = "AND its project dir, including uncommitted or unpushed work"
		}
		fmt.Printf("This permanently deletes project %s's state (journal, board, notes, hub) — %s.\nType the project id to confirm: ", id, what)
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		if strings.TrimSpace(line) != id {
			return fmt.Errorf("confirmation did not match; nothing deleted")
		}
	}
	if err := c.DeleteProject(id, purge, cmd.Bool("force")); err != nil {
		return err
	}
	fmt.Printf("deleted project %s\n", id)
	return nil
}

// projectAndNode returns the <id> <node> arguments.
func projectAndNode(cmd *cli.Command) (string, string, error) {
	if cmd.Args().Len() != 2 {
		return "", "", fmt.Errorf("expected a project id and a node id")
	}
	return cmd.Args().Get(0), cmd.Args().Get(1), nil
}

func attachProject(cmd *cli.Command, c projectAPI) error {
	id, node, err := projectAndNode(cmd)
	if err != nil {
		return err
	}
	if err := c.AttachProject(id, node); err != nil {
		return err
	}
	fmt.Printf("attached %s to project %s (it starts a session on its next heartbeat)\n", node, id)
	return nil
}

func detachProject(cmd *cli.Command, c projectAPI) error {
	id, node, err := projectAndNode(cmd)
	if err != nil {
		return err
	}
	if err := c.DetachProject(id, node); err != nil {
		return err
	}
	fmt.Printf("detached %s from project %s\n", node, id)
	return nil
}

func exportProject(cmd *cli.Command, c projectAPI) error {
	if n := cmd.Args().Len(); n < 1 || n > 2 {
		return fmt.Errorf("expected a project id and optionally a file")
	}
	id, file := cmd.Args().Get(0), cmd.Args().Get(1)
	if file == "" {
		file = id + "-" + time.Now().Format("20060102-150405") + ".tar.gz"
	}
	f, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err := c.ExportProject(context.Background(), id, f); err != nil {
		f.Close()
		os.Remove(file)
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	fmt.Printf("exported project %s to %s\n", id, file)
	return nil
}
