package ssh

import (
	"strings"
	"testing"

	"github.com/vallic/vallic-cli/internal/api"
)

// The string handed to ssh is parsed by a shell inside the container, so an
// argument that is quoted wrongly is an argument that becomes two — or, with
// a quote in it, becomes something else entirely. Wrapping in single quotes,
// and breaking an embedded single quote out into an escaped one, is the only
// form that is safe for every other character -- nothing inside single quotes
// is special to a POSIX shell.
func TestQuote(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"plain stays bare", "status", "status"},
		{"a flag stays bare", "--uri=https://example.com", "--uri=https://example.com"},
		{"a path stays bare", "/mnt/files/public", "/mnt/files/public"},
		{"empty becomes a quoted nothing", "", "''"},
		{"a space is quoted", "two words", "'two words'"},
		{"a semicolon is quoted", "status; rm -rf /", "'status; rm -rf /'"},
		{"a pipe is quoted", "status | tee out", "'status | tee out'"},
		{"a backtick is quoted", "echo `id`", "'echo `id`'"},
		{"a dollar is quoted", "echo $HOME", "'echo $HOME'"},
		{"an ampersand is quoted", "sleep 1 &", "'sleep 1 &'"},
		{"a newline is quoted", "one\ntwo", "'one\ntwo'"},

		// The case the naive implementation gets wrong. A closing quote, an
		// escaped literal quote, and a reopening quote.
		{"an embedded quote is broken out", "it's", `'it'\''s'`},
		{
			"a quote used to escape the quoting",
			`'; id; '`,
			`''\''; id; '\'''`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := quote(tc.in); got != tc.want {
				t.Errorf("quote(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// A command arrives as one argument to ssh, with each word quoted
// independently — which is what lets `vallic ssh -- drush "sql:query" "SELECT
// 1"` reach the container as three words rather than five.
func TestRunPassesOneQuotedString(t *testing.T) {
	target := targetFor(2299)

	cmd := target.Run([]string{"drush", "sql:query", "SELECT 1"}, false)

	last := cmd.Args[len(cmd.Args)-1]
	if last != "drush sql:query 'SELECT 1'" {
		t.Errorf("remote command = %q, want the last word quoted and the others bare", last)
	}

	if !containsInOrder(cmd.Args, "-p", "2299") {
		t.Errorf("args = %v, want the project's port", cmd.Args)
	}

	// -T where there is no terminal, or ssh warns about a pseudo-terminal it
	// could not allocate into whatever a pipeline was capturing.
	if !contains(cmd.Args, "-T") {
		t.Errorf("args = %v, want -T for a non-interactive command", cmd.Args)
	}
}

// A command line typed as one argument reaches the container's shell as it
// was typed. Quoted as one word, `-- 'curl -s localhost; ps'` asked sh for a
// program called that whole line and answered "not found".
func TestRunLinePassesTheLineAsTyped(t *testing.T) {
	target := targetFor(2299)

	line := `curl -s -o /dev/null -w "%{http_code}\n" http://localhost/; ps aux | grep nginx`
	cmd := target.RunLine(line, false)

	if last := cmd.Args[len(cmd.Args)-1]; last != line {
		t.Errorf("remote command = %q, want the line untouched", last)
	}
	if !contains(cmd.Args, "-T") {
		t.Errorf("args = %v, want -T for a non-interactive command", cmd.Args)
	}
}

// The environment's name and the container still lead a line, so the forced
// command knows where it goes on a machine carrying several.
func TestRunLineIsNamed(t *testing.T) {
	target := targetFor(2299)
	target.Name = "shop-production"
	target.Container = "vinyl"

	cmd := target.RunLine("varnishadm backend.list", false)

	if last := cmd.Args[len(cmd.Args)-1]; last != "shop-production @vinyl varnishadm backend.list" {
		t.Errorf("remote command = %q, want the name and the container before the line", last)
	}
}

// The port is never a constant. It is chosen at random per project in
// 2000-2999, so a client that assumed 22 or 2231 would be wrong for every
// project on the platform.
func TestPortComesFromTheTarget(t *testing.T) {
	for _, port := range []int{2000, 2231, 2457, 2999} {
		cmd := targetFor(port).Shell()

		if !containsInOrder(cmd.Args, "-p", itoa(port)) {
			t.Errorf("args = %v, want -p %d", cmd.Args, port)
		}
	}
}

// Both flags together. -i alone still lets the agent offer every key it holds
// first, and sshd allows six attempts before refusing — so a developer with a
// handful of keys is refused before the right one is tried, on a key that is
// correctly installed.
func TestIdentityIsOfferedExclusively(t *testing.T) {
	target := targetFor(2299)
	target.Identity = "/home/alice/.ssh/vallic"

	cmd := target.Shell()

	if !containsInOrder(cmd.Args, "-o", "IdentitiesOnly=yes") {
		t.Errorf("args = %v, want IdentitiesOnly=yes beside -i", cmd.Args)
	}

	if !containsInOrder(cmd.Args, "-i", "/home/alice/.ssh/vallic") {
		t.Errorf("args = %v, want the identity file", cmd.Args)
	}
}

// A verb is a word, and gets no pseudo-terminal: a dump is a stream and a pty
// in the middle of one would translate newlines and corrupt it.
func TestVerbStreamsWithoutATerminal(t *testing.T) {
	cmd := targetFor(2299).Verb("db-export", false)

	if contains(cmd.Args, "-t") {
		t.Errorf("args = %v, want no pty for a stream", cmd.Args)
	}

	if !contains(cmd.Args, "-T") {
		t.Errorf("args = %v, want -T", cmd.Args)
	}

	if cmd.Args[len(cmd.Args)-1] != "db-export" {
		t.Errorf("last arg = %q, want the verb", cmd.Args[len(cmd.Args)-1])
	}
}

// A dump is compressed on the wire only when asked, and never on the hop to
// the front: the ProxyCommand carries bytes ssh has already compressed.
func TestVerbCompressesOnlyWhenAsked(t *testing.T) {
	plain := targetFor(2299)

	if contains(plain.Verb("db-export", false).Args, "-C") {
		t.Error("compressed without being asked")
	}

	compressed := targetFor(2299)
	compressed.Compress = true
	compressed.Machine = "web-2"
	cmd := compressed.Verb("db-export", false)

	if !contains(cmd.Args, "-C") {
		t.Errorf("args = %v, want -C", cmd.Args)
	}

	for _, arg := range cmd.Args {
		if strings.HasPrefix(arg, "ProxyCommand=") && strings.Contains(arg, " -C") {
			t.Errorf("the hop compresses too: %q", arg)
		}
	}
}

// A prompt is the same verb mechanism with the pty asked for, because that is
// the only difference between a client that reads a dump and one somebody
// types into.
func TestVerbTakesATerminalWhenAsked(t *testing.T) {
	cmd := targetFor(2299).Verb("db-cli", true)

	if !contains(cmd.Args, "-t") {
		t.Errorf("args = %v, want a pty for a prompt", cmd.Args)
	}

	if contains(cmd.Args, "-T") {
		t.Errorf("args = %v, want no -T alongside the pty", cmd.Args)
	}

	if cmd.Args[len(cmd.Args)-1] != "db-cli" {
		t.Errorf("last arg = %q, want the verb", cmd.Args[len(cmd.Args)-1])
	}
}

// rsync gets the port and the identity through -e, because neither fits its
// own flags, and both sides end in a slash — which is what makes rsync copy
// the contents rather than nesting the directory inside itself.
func TestRsyncCarriesTheTransportAndTrailingSlashes(t *testing.T) {
	target := targetFor(2299)
	target.Identity = "/key"

	cmd := target.Rsync("./files/", target.Remote("/mnt/files/public/"), nil)

	transport := ""
	for i, arg := range cmd.Args {
		if arg == "-e" && i+1 < len(cmd.Args) {
			transport = cmd.Args[i+1]
		}
	}

	if !strings.Contains(transport, "-p 2299") {
		t.Errorf("-e %q, want the port in it", transport)
	}

	if !strings.Contains(transport, "IdentitiesOnly=yes") {
		t.Errorf("-e %q, want IdentitiesOnly in it", transport)
	}

	last := cmd.Args[len(cmd.Args)-1]
	if last != "vc-acme@acme-1-production.vallic.cloud:/mnt/files/public/" {
		t.Errorf("destination = %q, want user@host:path with a trailing slash", last)
	}
}

// A nil SSH target is a plain no from the control plane — the role does not
// admit a shell, or nothing runs the environment yet — and wants a sentence
// rather than a nil dereference.
func TestNilTargetIsAnError(t *testing.T) {
	_, err := New(&api.EnvironmentDetail{
		Environment: api.Environment{Slug: "acme-1-production"},
	}, "")

	var noShell *ErrNoShell
	if !asNoShell(err, &noShell) {
		t.Fatalf("error = %v, want an *ErrNoShell", err)
	}

	if !strings.Contains(err.Error(), "acme-1-production") {
		t.Errorf("error = %q, want the environment named", err)
	}

	if !strings.Contains(err.Error(), "developer") {
		t.Errorf("error = %q, want the role that would be enough", err)
	}
}

// On a machine staging and development share, the environment's name goes
// first in every command: without it the forced command cannot tell which
// one is meant, and a second environment made every login ask.
func TestNamedEnvironmentGoesFirstEverywhere(t *testing.T) {
	target := targetFor(2591)
	target.Name = "staging"

	shell := target.Shell()
	if got := shell.Args[len(shell.Args)-1]; got != "staging" {
		t.Errorf("shell ends with %q, want the name", got)
	}
	if !contains(shell.Args, "-t") {
		t.Errorf("shell = %v, want -t: the name is a command, and a command gets no terminal otherwise", shell.Args)
	}

	run := target.Run([]string{"drush", "status"}, false)
	if got := run.Args[len(run.Args)-1]; got != "staging drush status" {
		t.Errorf("run sends %q, want the name in front", got)
	}

	verb := target.Verb("db-export", false)
	if got := verb.Args[len(verb.Args)-1]; got != "staging db-export" {
		t.Errorf("verb sends %q, want the name in front", got)
	}

	rsync := target.Rsync("./files/", target.Remote("/mnt/files/public/"), nil)
	if !contains(rsync.Args, "--rsync-path=staging rsync") {
		t.Errorf("rsync = %v, want the name in --rsync-path", rsync.Args)
	}
}

// Without a name nothing changes: production has the port to itself.
func TestUnnamedEnvironmentSendsCommandsAsTheyAre(t *testing.T) {
	target := targetFor(2591)

	if got := target.Shell().Args; got[len(got)-1] != target.Destination() {
		t.Errorf("shell = %v, want nothing after the destination", got)
	}
	for _, arg := range target.Rsync("a", "b", nil).Args {
		if strings.HasPrefix(arg, "--rsync-path") {
			t.Errorf("rsync carries %q without a name", arg)
		}
	}
}

// Behind a balancer the login is carried on from the front to a web machine,
// and the hop names the machine; the login's host is the machine's label.
func TestJumpToIsTheDefaultBehindABalancer(t *testing.T) {
	target := targetFor(2417)
	target.JumpTo = "web-1"

	shell := target.Shell()
	if !contains(shell.Args, "ProxyCommand=ssh -p 2417 vc-acme@acme-1-production.vallic.cloud jump web-1") {
		t.Errorf("shell = %v, want the hop through the front", shell.Args)
	}
	if got := shell.Args[len(shell.Args)-1]; got != "vc-acme@web-1.acme-1-production.vallic.cloud" {
		t.Errorf("destination = %q, want the machine's label", got)
	}
}

// --machine picks one the environment has, and says which it has otherwise.
func TestMachineIsChosenFromTheEnvironments(t *testing.T) {
	target := targetFor(2417)
	target.Machines = []api.SSHMachine{{Name: "web-1", Role: "web"}, {Name: "web-2", Role: "web"}}

	if err := target.ChooseMachine("web-2"); err != nil || target.Machine != "web-2" {
		t.Fatalf("ChooseMachine = %v, machine %q", err, target.Machine)
	}
	err := target.ChooseMachine("db")
	if err == nil || !strings.Contains(err.Error(), "web-1, web-2") {
		t.Errorf("err = %v, want the machines listed", err)
	}
}

// A container goes in front of the command, marked, after any name.
func TestContainerIsMarkedInFrontOfTheCommand(t *testing.T) {
	target := targetFor(2417)
	target.Name = "staging"
	target.Container = "queue-1"

	run := target.Run([]string{"php", "artisan", "queue:failed"}, false)
	if got := run.Args[len(run.Args)-1]; got != "staging @queue-1 php artisan queue:failed" {
		t.Errorf("run sends %q", got)
	}
}

// rsync splits -e on spaces, so the hop is quoted as one argument.
func TestRsyncQuotesTheHop(t *testing.T) {
	target := targetFor(2417)
	target.JumpTo = "web-1"

	rsync := target.Rsync("./files/", target.Remote("/mnt/files/public/"), nil)
	for i, arg := range rsync.Args {
		if arg == "-e" && !strings.Contains(rsync.Args[i+1], "'ProxyCommand=ssh -p 2417 vc-acme@acme-1-production.vallic.cloud jump web-1'") {
			t.Errorf("-e %q, want the ProxyCommand quoted", rsync.Args[i+1])
		}
	}
}

// A worker is opened by its short name, on the worker machine, through the front.
func TestContainerByShortNameGoesToTheWorkerMachine(t *testing.T) {
	target := targetFor(2417)
	target.Machines = []api.SSHMachine{{Name: "web", Role: "web"}, {Name: "worker", Role: "worker"}}
	target.Workers = []string{"worker-queue-1", "worker-queue-2"}

	if err := target.ChooseContainer("queue-1"); err != nil {
		t.Fatal(err)
	}

	run := target.Run([]string{"php", "-v"}, false)
	if got := run.Args[len(run.Args)-1]; got != "@worker-queue-1 php -v" {
		t.Errorf("run sends %q", got)
	}
	if got := run.Args[len(run.Args)-2]; got != "vc-acme@worker.acme-1-production.vallic.cloud" {
		t.Errorf("destination = %q, want the worker machine", got)
	}
}

// A machine named on the command line is kept, and a name that is no worker is refused.
func TestContainerKeepsTheNamedMachineAndRefusesStrangers(t *testing.T) {
	target := targetFor(2417)
	target.Machines = []api.SSHMachine{{Name: "web", Role: "web"}, {Name: "worker", Role: "worker"}}
	target.Workers = []string{"worker-queue-1"}
	target.Machine = "web"

	if err := target.ChooseContainer("worker-queue-1"); err != nil || target.Machine != "web" {
		t.Fatalf("err %v, machine %q", err, target.Machine)
	}
	if err := target.ChooseContainer("mailer-1"); err == nil || !strings.Contains(err.Error(), "worker-queue-1") {
		t.Errorf("err = %v, want the workers listed", err)
	}
}

// On an extra, a container is the customer's own, not a worker, and goes to
// the extra's machine as named.
func TestContainerOnAnExtraIsTheExtrasOwn(t *testing.T) {
	target := targetFor(2417)
	target.Machines = []api.SSHMachine{{Name: "web", Role: "web"}, {Name: "worker", Role: "worker"}, {Name: "extra-voyager", Role: "extra"}}
	target.Workers = []string{"worker-queue-1"}

	if err := target.ChooseMachine("extra-voyager"); err != nil {
		t.Fatal(err)
	}
	if err := target.ChooseContainer("rembg"); err != nil {
		t.Fatalf("an extra's container was refused: %v", err)
	}

	run := target.Run([]string{"ls"}, false)
	if got := run.Args[len(run.Args)-1]; got != "@rembg ls" {
		t.Errorf("run sends %q", got)
	}
	if got := run.Args[len(run.Args)-2]; got != "vc-acme@extra-voyager.acme-1-production.vallic.cloud" {
		t.Errorf("destination = %q, want the extra's machine", got)
	}
}

func targetFor(port int) *Target {
	return &Target{SSHTarget: api.SSHTarget{
		Host:      "acme-1-production.vallic.cloud",
		Port:      port,
		User:      "vc-acme",
		DBExport:  "db-export",
		DBImport:  "db-import",
		FilesPath: "/mnt/files/public",
		HasKeys:   true,
	}}
}

func contains(haystack []string, needle string) bool {
	for _, s := range haystack {
		if s == needle {
			return true
		}
	}

	return false
}

func containsInOrder(haystack []string, first, second string) bool {
	for i := 0; i+1 < len(haystack); i++ {
		if haystack[i] == first && haystack[i+1] == second {
			return true
		}
	}

	return false
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}

	var digits []byte
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}

	return string(digits)
}

func asNoShell(err error, target **ErrNoShell) bool {
	if e, ok := err.(*ErrNoShell); ok {
		*target = e

		return true
	}

	return false
}
