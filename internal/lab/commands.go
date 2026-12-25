package lab

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"bento/internal/core"
	"bento/internal/urls"
)

// Usage lists the subcommands that act on a running lab.
const Usage = `  status                                   repositories, builds and pull requests
  features                                 the patch sets in /examples/features
  feature <name> [--tag "[env]"] [--branch b] [--no-pr]
                                           push a patch set and open its pull requests
  push <repo> <branch> <path=text|path=@file|path=-> ...
                                           commit file changes; = - deletes the file
  push --checkout <dir>                    commit the files of a working copy to its branch
  checkout <dir> [repo ...] [--branch b]   write repositories as Git working copies
  pr open <repo> <branch> --title t [--author ada]
  pr show <n> | pr title <n> <title> | pr abandon <n> | pr reactivate <n>
  merge <n> [--squash]                     complete a pull request
  comment <n> <text> [--author ada] [--thread n]
  pipeline <repo> [--delay 1m] [--fail] [--silent]
                                           how its builds behave from now on; no flag: normal
  wait                                     until every build has ended
  git down|up|reject-token|accept-token    trouble with the Git host
  connect <admin token>                    give every pipeline its own Bento token
`

// Run executes one subcommand and writes its result to out. Relative paths
// start at dir.
func (l *Lab) Run(ctx context.Context, dir string, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("name a command:\n" + Usage)
	}
	name, args := args[0], args[1:]
	if name == "pr" && len(args) > 0 {
		name, args = "pr "+args[0], args[1:]
	}
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var (
		tag      = flags.String("tag", "[env]", "")
		branch   = flags.String("branch", "", "")
		noPR     = flags.Bool("no-pr", false, "")
		title    = flags.String("title", "", "")
		author   = flags.String("author", "ada", "")
		thread   = flags.Int("thread", 0, "")
		squash   = flags.Bool("squash", false, "")
		delay    = flags.Duration("delay", 0, "")
		fail     = flags.Bool("fail", false, "")
		silent   = flags.Bool("silent", false, "")
		checkout = flags.String("checkout", "", "")
	)
	var pos []string
	for len(args) > 0 { // flags may stand anywhere
		if err := flags.Parse(args); err != nil {
			return err
		}
		if args = flags.Args(); len(args) > 0 {
			pos, args = append(pos, args[0]), args[1:]
		}
	}
	at := func(p string) string {
		if filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(dir, p)
	}
	want := func(least, most int) error {
		if len(pos) < least || len(pos) > most && most >= 0 {
			return errors.New("usage:\n" + usageOf(name))
		}
		return nil
	}
	number := func() (int, error) {
		n, err := strconv.Atoi(pos[0])
		if err != nil {
			return 0, fmt.Errorf("%q is not the number of a pull request", pos[0])
		}
		return n, nil
	}

	switch name {
	case "status":
		return l.showStatus(out)
	case "features":
		names, err := l.Features()
		if err != nil {
			return err
		}
		for _, n := range names {
			f, err := l.Feature(n)
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "%-20s %s, branch %s\n", n, f.Title, f.Branch)
		}
		return nil
	case "feature":
		if err := want(1, 1); err != nil {
			return err
		}
		if *noPR {
			commits, err := l.PushFeature(pos[0], *branch)
			for repo, c := range commits {
				fmt.Fprintf(out, "%s is at %s\n", repo, c.Short())
			}
			return err
		}
		prs, err := l.OpenFeature(pos[0], *branch, *tag)
		for repo, n := range prs {
			fmt.Fprintf(out, "pull request %d in %s: %s\n", n, repo, l.prURL(repo, n))
		}
		return err
	case "push":
		if *checkout != "" {
			repo, b, commit, err := l.PushCheckout(ctx, at(*checkout))
			if err == nil {
				fmt.Fprintf(out, "%s %s is at %s\n", repo, b, commit)
			}
			return err
		}
		if err := want(3, -1); err != nil {
			return err
		}
		files := map[string][]byte{}
		for _, change := range pos[2:] {
			p, text, ok := strings.Cut(change, "=")
			if !ok {
				return fmt.Errorf("%q is not path=text", change)
			}
			switch source, file := strings.CutPrefix(text, "@"); {
			case text == "-":
				files[p] = nil
			case file:
				raw, err := os.ReadFile(at(source))
				if err != nil {
					return err
				}
				files[p] = raw
			default:
				files[p] = []byte(text + "\n")
			}
		}
		commit, err := l.Push(core.RepoName(pos[0]), pos[1], files)
		if err == nil {
			fmt.Fprintf(out, "%s %s is at %s\n", pos[0], pos[1], commit)
		}
		return err
	case "checkout":
		if err := want(1, -1); err != nil {
			return err
		}
		repos := l.repos
		if len(pos) > 1 {
			repos = nil
			for _, r := range pos[1:] {
				repos = append(repos, core.RepoName(r))
			}
		}
		for _, repo := range repos {
			to := filepath.Join(at(pos[0]), string(repo))
			if err := l.WriteCheckout(ctx, repo, cmp.Or(*branch, "main"), to); err != nil {
				return err
			}
			fmt.Fprintln(out, to)
		}
		return nil
	case "pr open":
		if err := want(2, 2); err != nil {
			return err
		}
		n, err := l.OpenPR(core.RepoName(pos[0]), pos[1], *title, *author)
		if err == nil {
			fmt.Fprintf(out, "pull request %d: %s\n", n, l.prURL(core.RepoName(pos[0]), n))
		}
		return err
	case "pr show", "pr title", "pr abandon", "pr reactivate", "merge", "comment":
		count := 1
		if name == "pr title" || name == "comment" {
			count = 2
		}
		if err := want(count, count); err != nil {
			return err
		}
		n, err := number()
		if err != nil {
			return err
		}
		switch name {
		case "pr title":
			err = l.Retitle(n, pos[1])
		case "pr abandon":
			err = l.Abandon(n)
		case "pr reactivate":
			err = l.Reactivate(n)
		case "merge":
			_, err = l.Merge(n, *squash)
		case "comment":
			err = l.Comment(n, *thread, *author, pos[1])
		}
		if err != nil {
			return err
		}
		return l.showPR(out, n)
	case "pipeline":
		if err := want(1, 1); err != nil {
			return err
		}
		if !slices.Contains(l.repos, core.RepoName(pos[0])) {
			return fmt.Errorf("there is no repository %q", pos[0])
		}
		l.SetPipeline(core.RepoName(pos[0]), Pipeline{*delay, *fail, *silent})
		return nil
	case "wait":
		return l.WaitBuilds(ctx)
	case "git":
		if err := want(1, 1); err != nil {
			return err
		}
		switch pos[0] {
		case "down", "up":
			l.Host.SetDown(pos[0] == "down")
		case "reject-token", "accept-token":
			l.Host.RejectToken(pos[0] == "reject-token")
		default:
			return errors.New("usage:\n" + usageOf(name))
		}
		return nil
	case "connect":
		if err := want(1, 1); err != nil {
			return err
		}
		return l.Connect(ctx, pos[0])
	}
	return errors.New("unknown command " + name + "; there are:\n" + Usage)
}

func usageOf(name string) string {
	var out strings.Builder
	for line := range strings.Lines(Usage) {
		if strings.HasPrefix(line, "  "+strings.Fields(name)[0]+" ") {
			out.WriteString(line)
		}
	}
	return out.String()
}

func (l *Lab) prURL(repo core.RepoName, n int) string {
	return fmt.Sprintf("%s/pullrequest/%d", l.CloneURL(repo), n)
}

func (l *Lab) showStatus(out io.Writer) error {
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintf(w, "Bento config\t%s\nBento address\t%s\nGit host\t%s\nRegistry\t%s\n\n",
		l.Config, urls.Control(l.cfg), l.GitURL, l.Registry)
	fmt.Fprintln(w, "REPOSITORY\tBRANCH\tCOMMIT\tBUILD\tSECONDS\tBENTO\tPROBLEM")
	for _, b := range l.Builds() {
		problem, _, _ := strings.Cut(b.Problem, "\n")
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%.0f\t%s\t%s\n", b.Repo, b.Branch, b.Commit.Short(), b.State, b.Seconds, b.Hint, problem)
	}
	fmt.Fprintln(w, "\nPULL REQUEST\tREPOSITORY\tBRANCH\tSTATE\tTITLE\tENVIRONMENT\tTESTS")
	for n := 1; ; n++ {
		p, err := l.PR(n)
		if err != nil {
			break
		}
		says := func(name string) string {
			if s := p.Status(name); s.State != "" {
				return s.State + ": " + s.Description
			}
			return ""
		}
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\t%s\n", n, p.Repo, p.Source, p.State, p.Title, says(core.StatusEnvironment), says(core.StatusTests))
	}
	return w.Flush()
}

func (l *Lab) showPR(out io.Writer, n int) error {
	p, err := l.PR(n)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Pull request %d in %s, %s\n%s\n%s into %s at %s, by %s\n", n, p.Repo, p.State, p.Title, p.Source, p.Target, p.Head.Short(), cmp.Or(p.Author.Display, p.Author.Name))
	for _, s := range p.Statuses {
		fmt.Fprintf(out, "\nStatus %s/%s: %s, %s %s", s.Genre, s.Name, s.State, s.Description, s.TargetURL)
	}
	fmt.Fprintln(out)
	for _, c := range p.Comments {
		if !c.Deleted {
			fmt.Fprintf(out, "\n--- thread %d, %s, %s\n%s\n", c.Thread, cmp.Or(c.Author.Display, c.Author.Name), c.Published.Local().Format(time.TimeOnly), c.Text)
		}
	}
	return nil
}

// ---- the other side: a command that talks to a running lab ------------------------

// Call runs a subcommand in the lab whose folder is labDir.
func Call(ctx context.Context, labDir string, args []string, out io.Writer) error {
	answer, err := ask(ctx, labDir, args)
	if err != nil {
		return err
	}
	fmt.Fprint(out, answer.Output)
	if answer.Error != "" {
		return errors.New(answer.Error)
	}
	return nil
}

// ask fails when the lab does not answer, not when the subcommand fails.
func ask(ctx context.Context, labDir string, args []string) (runAnswer, error) {
	var answer runAnswer
	s, err := readState(labDir)
	if errors.Is(err, os.ErrNotExist) {
		return answer, fmt.Errorf("no lab runs in %s; start one with: lab up", labDir)
	}
	if err != nil {
		return answer, fmt.Errorf("read what runs in %s: %w", labDir, err)
	}
	wd, err := os.Getwd()
	if err != nil {
		return answer, err
	}
	body, err := json.Marshal(runRequest{args, wd})
	if err != nil {
		return answer, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.Git+"/lab/run", bytes.NewReader(body))
	if err != nil {
		return answer, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return answer, fmt.Errorf("the lab in %s does not answer; if it crashed, run: lab clean (%w)", labDir, err)
	}
	defer res.Body.Close()
	err = json.NewDecoder(res.Body).Decode(&answer)
	return answer, err
}

// Clean removes what a lab that did not end properly has left behind.
func Clean(labDir string) error {
	s, err := readState(labDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if Alive(labDir) {
		return fmt.Errorf("the lab in %s is running; end it with Ctrl-C", labDir)
	}
	if err := remove(s); err != nil {
		return err
	}
	return removeFiles(labDir)
}

// Alive reports whether the lab of a folder answers.
func Alive(labDir string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := ask(ctx, labDir, nil)
	return err == nil
}
