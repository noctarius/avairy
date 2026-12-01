package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"github.com/urfave/cli/v3"

	"avairy/internal/operator"
	"avairy/internal/project"
)

// localOperatorJoin is the operator-join core writes for consoles/CLIs on its own machine.
var localOperatorJoin = filepath.Join(".avairy", "operator-join")

// projectCommand manages the projects a running core hosts (PROPOSAL-MULTI-PROJECT.md §9) through
// the operator API, so it works against a local or a remote core alike.
func projectCommand() *cli.Command {
	return &cli.Command{
		Name:  "project",
		Usage: "create, edit, archive or delete the projects a core runs",
		Description: "Talks to a running core's operator API. Without --core/--join/--join-file it uses\n" +
			".avairy/operator-join from the current directory (i.e. a core started here).",
		Commands: []*cli.Command{
			{
				Name: "list", Aliases: []string{"ls"}, Usage: "list projects",
				Flags: operatorConnFlags(),
				Action: func(_ context.Context, cmd *cli.Command) error {
					return withProjectClient(cmd, listProjects)
				},
			},
			{
				Name: "create", Usage: "register a new project", ArgsUsage: "<id>",
				Flags: append(operatorConnFlags(),
					&cli.StringFlag{Name: "name", Usage: "display name (editable later)"},
					&cli.StringFlag{Name: "description", Usage: "brief handed to the project's agent sessions"},
					&cli.StringFlag{Name: "from", Usage: "the project's dir ON THE CORE MACHINE: seeded into the hub, synced both ways, and the canonical repo if it's a git repo (fixed at creation; relative paths resolve against this shell's dir)"},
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
				Name: "delete", Usage: "permanently delete an archived project's state on core", ArgsUsage: "<id>",
				Flags: append(operatorConnFlags(),
					&cli.BoolFlag{Name: "yes", Usage: "skip the confirmation prompt"},
				),
				Action: func(_ context.Context, cmd *cli.Command) error {
					return withProjectClient(cmd, deleteProject)
				},
			},
		},
	}
}

// withProjectClient connects to core's operator API and runs fn.
func withProjectClient(cmd *cli.Command, fn func(*cli.Command, *operator.Client) error) error {
	if cmd.String("core") == "" && cmd.String("join") == "" && cmd.String("join-file") == "" {
		if _, err := os.Stat(localOperatorJoin); err != nil {
			return fmt.Errorf("no core given: pass --core/--join/--join-file, or run from the dir of a core started with --advertise (%s)", localOperatorJoin)
		}
		if err := cmd.Set("join-file", localOperatorJoin); err != nil {
			return err
		}
	}
	core, token, httpClient, err := operatorConn(cmd)
	if err != nil {
		return err
	}
	return fn(cmd, operator.NewAPIClient(core, token, httpClient))
}

// projectID returns the single <id> argument.
func projectID(cmd *cli.Command) (string, error) {
	if cmd.Args().Len() != 1 {
		return "", fmt.Errorf("expected exactly one project id")
	}
	return cmd.Args().First(), nil
}

func listProjects(_ *cli.Command, c *operator.Client) error {
	list, err := c.ListProjects()
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tSTATE\tWORKSPACE\tCREATED")
	for _, m := range list {
		state := "active"
		if m.Archived {
			state = "archived"
		}
		ws := m.Workspace
		if ws == "" {
			ws = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", m.ID, m.DisplayName(), state, ws, m.Created.Local().Format("2006-01-02 15:04"))
	}
	return tw.Flush()
}

func createProject(cmd *cli.Command, c *operator.Client) error {
	id, err := projectID(cmd)
	if err != nil {
		return err
	}
	if !project.ValidID(id) {
		return project.ErrInvalidID
	}
	from := cmd.String("from")
	if from != "" && !filepath.IsAbs(from) {
		if from, err = filepath.Abs(from); err != nil {
			return err
		}
	}
	m, err := c.CreateProject(id, cmd.String("name"), cmd.String("description"), from)
	if err != nil {
		return err
	}
	fmt.Printf("created project %s\n", m.ID)
	return nil
}

func setProject(cmd *cli.Command, c *operator.Client) error {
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
	if p.Name == nil && p.Description == nil {
		return fmt.Errorf("nothing to change: pass --name and/or --description")
	}
	if _, err := c.UpdateProject(id, p); err != nil {
		return err
	}
	fmt.Printf("updated project %s\n", id)
	return nil
}

func archiveProject(cmd *cli.Command, c *operator.Client) error {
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

func unarchiveProject(cmd *cli.Command, c *operator.Client) error {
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

func deleteProject(cmd *cli.Command, c *operator.Client) error {
	id, err := projectID(cmd)
	if err != nil {
		return err
	}
	if !cmd.Bool("yes") {
		fmt.Printf("This permanently deletes project %s's state on core (journal, board, notes, hub).\nType the project id to confirm: ", id)
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		if strings.TrimSpace(line) != id {
			return fmt.Errorf("confirmation did not match; nothing deleted")
		}
	}
	if err := c.DeleteProject(id); err != nil {
		return err
	}
	fmt.Printf("deleted project %s\n", id)
	return nil
}
