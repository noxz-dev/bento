package lab

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"bento/internal/core"
)

// handler serves the Git host. Pushes made through its control surface start a
// pipeline too, and the two addresses a person or git may open are added.
func (l *Lab) handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/", l.Host)
	mux.HandleFunc("POST /control/repos/{repo}/commits", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<20))
		var in struct{ Branch string }
		_ = json.Unmarshal(body, &in)
		r.Body = io.NopCloser(bytes.NewReader(body))
		var out struct{ Commit core.Commit }
		if l.relay(w, r, &out) {
			if in.Branch == "" {
				in.Branch = "main"
			}
			l.pushed(core.RepoName(r.PathValue("repo")), in.Branch, out.Commit)
		}
	})
	mux.HandleFunc("POST /control/repos/{repo}/pulls/{n}/merge", func(w http.ResponseWriter, r *http.Request) {
		var out struct {
			Target      string
			MergeCommit core.Commit `json:"merge_commit"`
		}
		if l.relay(w, r, &out) {
			l.pushed(core.RepoName(r.PathValue("repo")), out.Target, out.MergeCommit)
		}
	})
	mux.HandleFunc("GET "+projectPath+"/_git/{repo}/info/refs", l.refs)
	mux.HandleFunc("GET "+projectPath+"/_git/{repo}/pullrequest/{n}", l.page)
	mux.HandleFunc("POST /lab/run", l.runCommand)
	return mux
}

// relay passes a request to the Git host and reads its answer.
func (l *Lab) relay(w http.ResponseWriter, r *http.Request, out any) (ok bool) {
	res, err := l.Host.RoundTrip(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return false
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	maps.Copy(w.Header(), res.Header)
	w.WriteHeader(res.StatusCode)
	_, _ = w.Write(body)
	return res.StatusCode == http.StatusOK && json.Unmarshal(body, out) == nil
}

// refs is the first answer of Git's protocol: the list of branches. It is all
// that git ls-remote asks for.
func (l *Lab) refs(w http.ResponseWriter, r *http.Request) {
	repo := core.RepoName(r.PathValue("repo"))
	main, err := l.Host.Head(repo, "main")
	if err != nil || r.URL.Query().Get("service") != "git-upload-pack" {
		http.Error(w, "The lab answers git ls-remote for its repositories, and no other Git command. Use lab push instead of git push.", http.StatusNotFound)
		return
	}
	l.mu.Lock()
	branches := slices.Sorted(maps.Keys(l.branches[repo]))
	l.mu.Unlock()
	var b strings.Builder
	line := func(s string) { fmt.Fprintf(&b, "%04x%s", len(s)+4, s) }
	line("# service=git-upload-pack\n")
	b.WriteString("0000")
	line(string(main) + " HEAD\x00symref=HEAD:refs/heads/main agent=lab\n")
	for _, name := range branches {
		if head, err := l.Host.Head(repo, name); err == nil {
			line(string(head) + " refs/heads/" + name + "\n")
		}
	}
	b.WriteString("0000")
	w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
	_, _ = io.WriteString(w, b.String())
}

// page shows a pull request at the address Bento links to.
func (l *Lab) page(w http.ResponseWriter, r *http.Request) {
	n, _ := strconv.Atoi(r.PathValue("n"))
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if err := l.showPR(w, n); err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
	}
}

type runRequest struct {
	Args []string `json:"args"`
	Dir  string   `json:"dir"` // paths in Args are relative to it
}

type runAnswer struct {
	Output string `json:"output"`
	Error  string `json:"error,omitempty"`
}

// runCommand executes a subcommand of the lab command. Browsers cannot send
// this content type to another site without asking, so no web page can call it.
func (l *Lab) runCommand(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Content-Type") != "application/json" {
		http.Error(w, "want application/json", http.StatusUnsupportedMediaType)
		return
	}
	var in runRequest
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var out bytes.Buffer
	answer := runAnswer{}
	if err := l.Run(r.Context(), in.Dir, in.Args, &out); err != nil {
		answer.Error = err.Error()
	}
	answer.Output = out.String()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(answer)
}
