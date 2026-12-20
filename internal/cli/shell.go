package cli

import (
	"context"
	"flag"
	"fmt"
	"os/exec"
	"strings"

	"github.com/vallic/vallic-cli/internal/api"
	"github.com/vallic/vallic-cli/internal/output"
	vssh "github.com/vallic/vallic-cli/internal/ssh"
)

// identityFlag is shared by every command that opens a connection.
func identityFlag(fs *flag.FlagSet, into *string) {
	fs.StringVar(into, "identity", "", "the private key to offer (default: VALLIC_SSH_KEY, or whatever ssh would choose)")
	fs.StringVar(into, "i", "", "the private key to offer")
}

// target resolves an environment and builds a connection to it.
func (e *Env) sshTarget(ctx context.Context, positional, identity string) (*vssh.Target, error) {
	target, _, err := e.sshTargetFor(ctx, positional, identity)

	return target, err
}

// sshTargetFor is sshTarget, keeping the project and environment it resolved
// for a command that names something after them.
func (e *Env) sshTargetFor(ctx context.Context, positional, identity string) (*vssh.Target, *Target, error) {
	resolved, err := e.ResolveEnvironment(ctx, positional)
	if err != nil {
		return nil, nil, err
	}

	detail, err := e.Detail(ctx, resolved)
	if err != nil {
		return nil, nil, err
	}

	target, err := vssh.New(detail, identity)
	if err != nil {
		return nil, nil, err
	}

	if !target.HasKeys {
		// A warning, not a refusal. The control plane says whether this
		// person has a key on file, and without one the connection is
		// correctly formed and will still be refused — so saying where the
		// fix is beats letting sshd answer with "Permission denied
		// (publickey)".
		cfg, _ := e.Config()
		e.Printer.Warn("you have no SSH key on file; add one with `vallic ssh-key add`, or at %s", keysPage(cfg.API))
	}

	return target, resolved, nil
}

// sshCommand opens a shell, or runs one command.
func sshCommand() *Command {
	var (
		identity  string
		dryRun    bool
		machine   string
		container string
	)

	cmd := &Command{
		Name:    "ssh",
		Summary: "open a shell in an environment",
		Usage:   "ssh [<env>] [-- <command>...]",
		Long: `Lands in the application container as the user the site runs as,
in /var/www/html, with the container's own environment — so drush, DB_HOST and
the rest are all there. The live code is one level down in current/, and it is
read only: a change to it goes through a deploy.

Nothing runs on the host. The account on the far side has a forced command
that hands what you asked for to a shell inside the container, and sshd
refuses every kind of forwarding.

With -- it runs one command instead of opening a shell. Several words are
passed on each as one word; a single quoted argument is a command line, for
the shell inside the container to parse, pipes and semicolons included:

    vallic ssh production -- drush sql:query "SELECT 1"
    vallic ssh production -- 'curl -s localhost | head -5; ls current'

An environment on several machines is reached through its front, which carries
the connection on to the machine: --machine names one (` + "`vallic env info`" + ` lists
them), and without it the login goes where the site runs. --container opens a
worker's container instead of the application's — on the worker machine where
there is one — by its full name or the short one. On an extra's machine it
names one of the extra's own containers:

    vallic ssh production --machine web-2
    vallic ssh production --container queue-1 -- php artisan queue:failed
    vallic ssh production --machine extra-voyager --container rembg`,
		Flags: func(fs *flag.FlagSet) {
			identityFlag(fs, &identity)
			fs.BoolVar(&dryRun, "dry-run", false, "print the ssh command instead of running it")
			fs.StringVar(&machine, "machine", "", "which of the environment's machines to log in to")
			fs.StringVar(&container, "container", "", "a container to open other than the application's, such as a worker or one of an extra's")
		},
	}

	cmd.Run = func(ctx context.Context, env *Env, args []string) error {
		positional, remote := splitRemote(env, args)

		target, err := env.sshTarget(ctx, positional, identity)
		if err != nil {
			return err
		}
		if err := target.ChooseMachine(machine); err != nil {
			return err
		}
		if err := target.ChooseContainer(container); err != nil {
			return err
		}

		var process *exec.Cmd
		switch {
		case len(remote) == 1:
			// One argument is a command line, quoted locally to keep it
			// whole: `-- 'curl -s localhost | head'`. Passed on as it is,
			// for the shell inside the container to parse, as ssh does.
			process = target.RunLine(remote[0], false)
		case len(remote) > 1:
			// Several are words, each kept whole on the far side:
			// `-- drush sql:query "SELECT 1"`.
			process = target.Run(remote, false)
		default:
			process = target.Shell()
		}

		return runOrPrint(env, process, dryRun)
	}

	return cmd
}

// drushCommand runs drush in the application container.
//
// A passthrough over the same forced command `ssh --` uses, and nothing more.
// It exists because a Drupal host whose CLI does not say `drush` is a Drupal
// host that looks like it does not know what it is hosting, and because
// `vallic ssh -- drush` is three words of ceremony around the one people
// actually want.
//
// Not gated on the project being Drupal. The environment detail does not carry
// a project type, and asking for one would be a second request to refuse
// something the container refuses for itself in a sentence that names drush.
func drushCommand() *Command {
	var (
		identity string
		dryRun   bool
	)

	cmd := &Command{
		Name:    "drush",
		Summary: "run drush in an environment",
		Usage:   "drush [<env> --] <args>...",
		Long: `Runs drush inside the application container, as the user the site
runs as, with the container's own environment. The same forced command
` + "`vallic ssh`" + ` uses, so there is no capability here that a shell did not
already have.

    vallic drush status
    vallic drush cr
    vallic drush sql:query 'SELECT 1'

Everything after the command name is drush's, so flags are passed through
untouched rather than read here. That is why naming an environment needs the
separator, which is the one shape a plain argument could be confused with:

    vallic drush staging -- updb -y

Without it the environment comes from the checkout, like every other command.`,
		Flags: func(fs *flag.FlagSet) {
			identityFlag(fs, &identity)
			fs.BoolVar(&dryRun, "dry-run", false, "print the ssh command instead of running it")
		},
	}

	cmd.Run = func(ctx context.Context, env *Env, args []string) error {
		positional, remote := splitDrush(env, args)

		target, err := env.sshTarget(ctx, positional, identity)
		if err != nil {
			return err
		}

		// drush with nothing after it prints drush's own help, which is a
		// reasonable thing to have asked for and not worth refusing here.
		return runOrPrint(env, target.Run(append([]string{"drush"}, remote...), false), dryRun)
	}

	return cmd
}

// splitDrush reads an optional environment and the drush command.
//
// Deliberately not splitRemote. `vallic ssh production ls` reads the first
// word as the environment because that is how ssh is typed, but
// `vallic drush status` is the natural form and has no environment in it at
// all. Reading `status` as an environment would refuse a correct command with
// a message about environments, so without a separator every word is drush's.
func splitDrush(env *Env, args []string) (positional string, remote []string) {
	if passthrough, found := env.Passthrough(); found {
		return firstOf(args), passthrough
	}

	return "", args
}

// dbCommand moves a database in or out.
func dbCommand() *Command {
	var (
		identity string
		dryRun   bool
		gzipped  bool
		file     string
		part     dumpPart
	)

	flags := func(fs *flag.FlagSet) {
		identityFlag(fs, &identity)
		fs.BoolVar(&dryRun, "dry-run", false, "print the ssh command instead of running it")
	}

	return &Command{
		Name:    "db",
		Summary: "move a database in or out of an environment",
		Long: `Both directions stream, so size is not a limit and neither is a
request timeout.

    vallic db dump production          a file, named for the project and environment
    vallic db export production > f    a stream, for a pipeline
    vallic db import staging -f f      a file or a stream, gzip or not

What runs on the far side is a verb, not a command: the agent expands
db-export and db-import inside the container into the engine's own client —
mysqldump or pg_dump, mysql or psql — with credentials that come from the
container's environment and never appear on a command line. Which engine it
is is decided in the container, not guessed from here.`,
		Children: []*Command{
			dbDumpCommand(),
			dbSizeCommand(),
			{
				Name:    "export",
				Summary: "stream a dump out, to stdout",
				Usage:   "db export [<env>] [--gzip] [--table <t>]... [--exclude-table <t>]... [--schema-only] > dump.sql",
				Long: `The dump on standard output, for a redirect or a pipe. Refused onto a
terminal, where it would scroll past and be gone: ` + "`vallic db dump`" + ` writes a
file named for it instead.

--gzip compresses it on the way out. --table, --exclude-table and
--schema-only take part of the database, as db dump's do.`,
				Flags: func(fs *flag.FlagSet) {
					flags(fs)
					fs.BoolVar(&gzipped, "gzip", false, "compress the dump")
					fs.BoolVar(&gzipped, "z", false, "compress the dump")
					part.flags(fs)
				},
				Run: func(ctx context.Context, env *Env, args []string) error {
					if err := ensureNoExtra(nil, args, 1); err != nil {
						return err
					}

					if err := part.check(); err != nil {
						return err
					}

					target, err := env.sshTarget(ctx, first(args), identity)
					if err != nil {
						return err
					}

					verb, err := part.verb(target)
					if err != nil {
						return err
					}

					target.Compress = true

					return streamDump(env, target.Verb(verb, false), gzipped, dryRun, target.Host)
				},
			},
			{
				Name:    "import",
				Summary: "stream a dump in, from a file or stdin",
				Usage:   "db import [<env>] [--file <dump>] < dump.sql",
				Long: `Reads the dump from --file (-f), or from standard input. A gzip dump is
decompressed on the way in, whichever it came from, so what db dump --gzip
wrote goes straight back:

    vallic db import staging -f acme--production--dump.sql.gz
    vallic db import staging < production.sql

It is read into the environment's database as it is, over what is there.`,
				Flags: func(fs *flag.FlagSet) {
					flags(fs)
					fs.StringVar(&file, "file", "", "the dump to read, instead of standard input")
					fs.StringVar(&file, "f", "", "the dump to read")
				},
				Run: func(ctx context.Context, env *Env, args []string) error {
					if err := ensureNoExtra(nil, args, 1); err != nil {
						return err
					}

					if file == "" && env.stdinIsTerminal() {
						// stdin is the terminal, which means no redirect was
						// given and this would sit waiting for somebody to
						// type a database. Better to say so than to hang.
						return Usagef(nil, "nothing to import: name a dump with --file, or redirect one in, as `vallic db import < dump.sql`")
					}

					target, err := env.sshTarget(ctx, first(args), identity)
					if err != nil {
						return err
					}

					if target.DBImport == "" {
						return fmt.Errorf("this environment runs no database")
					}

					process := target.Verb(target.DBImport, false)

					if dryRun {
						// By the name, since the dump is not opened for a dry
						// run: the bytes decide on a real one.
						switch {
						case strings.HasSuffix(file, ".gz"):
							env.Printer.Line("gunzip -c %s | %s", vssh.Quote(file), vssh.Describe(process))
						case file != "":
							env.Printer.Line("%s < %s", vssh.Describe(process), vssh.Quote(file))
						default:
							env.Printer.Line("%s", vssh.Describe(process))
						}

						return nil
					}

					input, described, closer, err := openDump(env, file)
					if err != nil {
						return err
					}
					defer closer()

					process.Stdin = input

					env.Printer.Say("Reading %s into the database on %s…", described, target.Host)

					return runOrPrint(env, process, false)
				},
			},
		},
	}
}

// sqlCommand is a database prompt, or one query.
func sqlCommand() *Command {
	var identity string
	var dryRun bool

	return &Command{
		Name:    "sql",
		Summary: "open a database prompt in an environment, or run a query",
		Usage:   "sql [<env>] [-- <query>]",
		Long: `A prompt inside the container, not a local port.

What you get is the engine's own client, running beside the site, reading its
credentials from the container's environment. For a desktop client on a local
port instead, see vallic tunnel.

After -- it runs that query and prints what the client answers, and with input
redirected it runs what it reads:

    vallic sql production -- 'SELECT COUNT(*) FROM users'
    vallic sql staging < fix.sql`,
		Flags: func(fs *flag.FlagSet) {
			identityFlag(fs, &identity)
			fs.BoolVar(&dryRun, "dry-run", false, "print the ssh command instead of running it")
		},
		Run: func(ctx context.Context, env *Env, args []string) error {
			if len(args) > 1 {
				// Most often a query typed without the separator, which is
				// the one thing that tells it from an environment's name.
				return Usagef(nil, "unexpected argument %q; a query goes after --, as `vallic sql %s -- 'SELECT 1'`", args[1], args[0])
			}

			query, hasQuery := env.Passthrough()

			if hasQuery && len(query) == 0 {
				return Usagef(nil, "nothing after --: name the query, as `vallic sql -- 'SELECT 1'`")
			}

			target, err := env.sshTarget(ctx, first(args), identity)
			if err != nil {
				return err
			}

			// The verb the control plane named, not one spelled here. Empty
			// means the stack runs no database — which is also the only
			// honest way to know, since the engine is decided in the
			// container rather than out here.
			if target.DBCLI == "" {
				return fmt.Errorf("this environment runs no database")
			}

			switch {
			case hasQuery:
				// The verb is a fixed word and takes no arguments, so the
				// query goes in the way a file would: on the client's input,
				// with no terminal, where both clients run what they read and
				// print the answer.
				process := target.Verb(target.DBCLI, false)
				joined := strings.Join(query, " ")

				if dryRun {
					env.Printer.Line("printf '%%s\\n' %s | %s", vssh.Quote(joined), vssh.Describe(process))

					return nil
				}

				process.Stdin = strings.NewReader(joined + "\n")

				return runOrPrint(env, process, false)
			case !env.stdinIsTerminal():
				// Input redirected: the same, from whatever was given.
				return runOrPrint(env, target.Verb(target.DBCLI, false), dryRun)
			default:
				// A terminal, because this is a prompt: the forced command
				// asks sshd for a pty and that is what makes the client
				// interactive rather than something that reads stdin and
				// exits.
				return runOrPrint(env, target.Verb(target.DBCLI, true), dryRun)
			}
		},
	}
}

// mountCommand copies files in and out.
func mountCommand() *Command {
	var identity string
	var dryRun bool
	var delete_ bool
	var area string

	flags := func(fs *flag.FlagSet) {
		identityFlag(fs, &identity)
		fs.BoolVar(&dryRun, "dry-run", false, "print the rsync command instead of running it")
		fs.StringVar(&area, "area", "public", "which writable area: public, private, or mounts/<name>")
	}

	return &Command{
		Name:    "mount",
		Aliases: []string{"files"},
		Summary: "copy files in and out of an environment",
		Long: `rsync, so a transfer resumes rather than restarting and tens of
thousands of small files are copied incrementally.

Aimed at a directory that survives a deploy. The release itself is mounted read
only, so a path inside the code is a transfer that fails.

--area chooses which one. There are three kinds:

    public              served to the internet
    private             written by the application, never served
    mounts/<name>       a directory vallic.yaml asked to keep

` + "`vallic mount list`" + ` prints what this environment actually has, and its
NAME column is exactly what --area takes.

The mounts are the deployed release's, not your working tree's: a directory
exists because a deploy made it, so one added to vallic.yaml and not yet
deployed is a path rsync would fail on.`,
		Children: []*Command{
			{
				Name:    "list",
				Summary: "list the writable areas this environment has",
				Usage:   "mount list [<env>]",
				Flags:   flags,
				Run: func(ctx context.Context, env *Env, args []string) error {
					target, err := env.sshTarget(ctx, first(args), identity)
					if err != nil {
						return err
					}

					areas := target.WritablePaths

					// An older control plane sends none. Said as what it is,
					// rather than printing an empty table that reads as "this
					// environment has nowhere to write".
					if len(areas) == 0 {
						env.Printer.Say("This control plane lists no areas; only the public one can be reached.")
						areas = []api.WritablePath{{Name: "public", Path: target.FilesPath, Kind: "public"}}
					}

					table := output.Table{
						Columns: []string{"name", "kind", "path"},
						Empty:   "This environment has no writable areas.",
					}

					for i := range areas {
						table.Rows = append(table.Rows, []string{areas[i].Name, areas[i].Kind, areas[i].Path})
					}

					if env.Printer.Structured() {
						return env.Printer.Value(map[string]any{"writable_paths": areas})
					}

					return env.Printer.Print(table, nil)
				},
			},
			{
				Name:    "path",
				Summary: "print the writable path on the far side",
				Usage:   "mount path [<env>] [--area <name>]",
				Flags:   flags,
				Run: func(ctx context.Context, env *Env, args []string) error {
					target, err := env.sshTarget(ctx, first(args), identity)
					if err != nil {
						return err
					}

					path, err := resolveArea(&target.SSHTarget, area)
					if err != nil {
						return err
					}

					env.Printer.Line("%s", path)

					return nil
				},
			},
			{
				Name:    "download",
				Summary: "copy files down, into a local directory",
				Usage:   "mount download [<env>] <local-dir> [--area <name>]",
				Flags:   flags,
				Run: func(ctx context.Context, env *Env, args []string) error {
					positional, local, err := splitMountArgs(args)
					if err != nil {
						return err
					}

					target, err := env.sshTarget(ctx, positional, identity)
					if err != nil {
						return err
					}

					remote, err := resolveArea(&target.SSHTarget, area)
					if err != nil {
						return err
					}

					// Trailing slashes on both sides, which is what makes
					// rsync copy the *contents* rather than nesting the
					// directory inside itself. The single most common rsync
					// mistake, and one the CLI can simply not make.
					source := target.Remote(withSlash(remote))

					return runOrPrint(env, target.Rsync(source, withSlash(local), nil), dryRun)
				},
			},
			{
				Name:    "upload",
				Summary: "copy files up, from a local directory",
				Usage:   "mount upload [<env>] <local-dir> [--area <name>]",
				Flags: func(fs *flag.FlagSet) {
					flags(fs)
					fs.BoolVar(&delete_, "delete", false, "remove files on the far side that are not local")
				},
				Run: func(ctx context.Context, env *Env, args []string) error {
					positional, local, err := splitMountArgs(args)
					if err != nil {
						return err
					}

					target, err := env.sshTarget(ctx, positional, identity)
					if err != nil {
						return err
					}

					remote, err := resolveArea(&target.SSHTarget, area)
					if err != nil {
						return err
					}

					var extra []string
					if delete_ {
						// Confirmed, because --delete against a live site's
						// files directory is the one flag here that destroys
						// something no deploy puts back. The area is named in
						// the question: "under /mnt/files/private" and "under
						// /mnt/files/public" are very different sentences to
						// agree to.
						if !env.confirm(fmt.Sprintf(
							"--delete will remove files under %s on %s that are not in %s. Continue?",
							remote, target.Host, local,
						)) {
							return fmt.Errorf("cancelled")
						}

						extra = append(extra, "--delete")
					}

					destination := target.Remote(withSlash(remote))

					return runOrPrint(env, target.Rsync(withSlash(local), destination, extra), dryRun)
				},
			},
		},
	}
}

// splitRemote separates an environment name from the command to run.
//
// With a "--" the split is unambiguous and the dispatcher has already made
// it: everything before is this command's, everything after is the far
// side's. Without one, a second argument is still taken as a command, so
// `vallic ssh production drush status` works — but the help shows the
// separator, because without it a command whose first word happens to name
// an environment cannot be told from an environment.
func splitRemote(env *Env, args []string) (positional string, remote []string) {
	if passthrough, found := env.Passthrough(); found {
		return firstOf(args), passthrough
	}

	if len(args) > 1 {
		return args[0], args[1:]
	}

	return firstOf(args), nil
}

// splitMountArgs reads an optional environment and a required local path.
func splitMountArgs(args []string) (positional, local string, err error) {
	switch len(args) {
	case 1:
		return "", args[0], nil
	case 2:
		return args[0], args[1], nil
	case 0:
		return "", "", Usagef(nil, "name a local directory")
	default:
		return "", "", Usagef(nil, "unexpected argument %q", args[2])
	}
}

func withSlash(path string) string {
	if path == "" {
		return path
	}

	if path[len(path)-1] == '/' {
		return path
	}

	return path + "/"
}

func firstOf(args []string) string {
	if len(args) > 0 {
		return args[0]
	}

	return ""
}

// runOrPrint runs a command, or prints it.
func runOrPrint(env *Env, cmd *exec.Cmd, dryRun bool) error {
	if dryRun {
		env.Printer.Line("%s", vssh.Describe(cmd))

		return nil
	}

	if _, err := exec.LookPath(cmd.Path); err != nil {
		if cmd.Args[0] == "rsync" {
			return fmt.Errorf("rsync is not installed, and this command needs it")
		}

		return fmt.Errorf("%s is not installed, and this command needs it", cmd.Args[0])
	}

	err := cmd.Run()

	// An exit status from the far side is the far side's answer, not a
	// failure of this CLI — a drush command that exited 1 should exit 1 here
	// and print nothing extra. Reported as its own type so the top level can
	// pass the code through.
	var exitErr *exec.ExitError
	if err != nil && asExitError(err, &exitErr) {
		return &PassthroughError{Code: exitErr.ExitCode()}
	}

	return err
}

// PassthroughError carries a child process's exit code to the top level.
type PassthroughError struct {
	Code int
}

func (e *PassthroughError) Error() string {
	return fmt.Sprintf("command exited %d", e.Code)
}

func asExitError(err error, target **exec.ExitError) bool {
	if exitErr, ok := err.(*exec.ExitError); ok {
		*target = exitErr

		return true
	}

	return false
}

// resolveArea turns an --area name into the path on the far side.
//
// Refused rather than guessed. A name this cannot resolve is either a typo or a
// mount that has not been deployed yet, and both produce the same thing if the
// path is assembled optimistically: an rsync against a directory that is not
// there, which fails with rsync's own message about a protocol error rather
// than with the one sentence that would have helped.
//
// The refusal lists what this environment does have, because the answer is
// almost always one of them spelled differently -- `uploads` for
// `mounts/uploads` most of all.
func resolveArea(target *api.SSHTarget, area string) (string, error) {
	area = strings.TrimSuffix(strings.TrimSpace(area), "/")

	if area == "" {
		area = "public"
	}

	if path, ok := target.WritablePathFor(area); ok {
		return path, nil
	}

	available := target.WritablePathNames()

	if len(available) == 0 {
		return "", fmt.Errorf(
			"this control plane does not say which areas exist, so only --area public can be used",
		)
	}

	// The common near-miss: a declared mount named without its prefix. Worth
	// its own sentence, because "uploads is not an area, try mounts/uploads"
	// is a different thing to read than a list.
	if _, ok := target.WritablePathFor("mounts/" + area); ok {
		return "", fmt.Errorf("no area called %q; the mount is spelled mounts/%s", area, area)
	}

	return "", fmt.Errorf(
		"no area called %q here\n  this environment has: %s\n  `vallic mount list` shows them with their paths",
		area, strings.Join(available, ", "),
	)
}
