package azuredevops

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"

	"bento/internal/core"
)

const maxBody = 64 << 20

// notFoundError carries the server's own error key. Only a few 404s are an
// answer; the rest must stay errors, so callers have to look at the key.
type notFoundError struct{ key, message string }

func (e *notFoundError) Error() string { return e.message }

// errRefused marks an answer that repeating the request will not change.
var errRefused = errors.New("request refused")

func missingKey(err error) string {
	if e, ok := errors.AsType[*notFoundError](err); ok {
		return e.key
	}
	return ""
}

func (p *Provider) repoURL(repo core.RepoName, path string) string {
	return p.base + "/_apis/git/repositories/" + url.PathEscape(string(repo)) + path
}

// getJSON decodes the answer of a GET into out.
func (p *Provider) getJSON(ctx context.Context, u string, q url.Values, out any) (http.Header, error) {
	return p.do(ctx, http.MethodGet, u, q, nil, out)
}

// do sends one request. out is a JSON target, a *[]byte for raw content, or nil.
// body is sent as JSON, or as it is when it is a []byte.
func (p *Provider) do(ctx context.Context, method, u string, q url.Values, body, out any) (http.Header, error) {
	if q == nil {
		q = url.Values{}
	}
	q.Set("api-version", p.apiVersion)
	var rd io.Reader
	kind := "application/json"
	if file, ok := body.([]byte); ok {
		rd, kind = bytes.NewReader(file), "application/octet-stream"
	} else if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u+"?"+q.Encode(), rd)
	if err != nil {
		return nil, core.Wrap(core.ReasonGitUnavailable, err, "build request to the Git host")
	}
	token, err := p.token()
	if err != nil {
		return nil, core.Wrap(core.ReasonGitUnavailable, err, "read the Git host token")
	}
	req.SetBasicAuth("", token)
	_, raw := out.(*[]byte)
	if raw {
		req.Header.Set("Accept", "application/octet-stream")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	if body != nil {
		req.Header.Set("Content-Type", kind)
	}

	resp, err := p.http.Do(req)
	if err != nil {
		return nil, core.Wrap(core.ReasonGitUnavailable, err, "the Git host did not answer")
	}
	defer resp.Body.Close()
	if rejected(resp) {
		return nil, core.Wrap(core.ReasonGitUnavailable, core.ErrTokenRejected, "the Git host rejected the token (HTTP %d)", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, core.Wrap(core.ReasonGitUnavailable, err, "read the answer of the Git host")
	}
	if len(b) > maxBody {
		return nil, core.Errorf(core.ReasonGitUnavailable, "the answer of the Git host is larger than %d MiB", maxBody>>20)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var e struct {
			Message string `json:"message"`
			TypeKey string `json:"typeKey"`
		}
		_ = json.Unmarshal(b, &e)
		if e.Message == "" {
			e.Message = http.StatusText(resp.StatusCode)
		}
		if resp.StatusCode == http.StatusNotFound {
			return nil, &notFoundError{key: e.TypeKey, message: e.Message}
		}
		var cause error
		if resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests {
			cause = errRefused
		}
		return nil, core.Wrap(core.ReasonGitUnavailable, cause, "the Git host answered HTTP %d: %s", resp.StatusCode, e.Message)
	}
	if raw {
		*out.(*[]byte) = b
		return resp.Header, nil
	}
	if out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			return nil, core.Wrap(core.ReasonGitUnavailable, err, "the Git host sent an answer that is not valid JSON")
		}
	}
	return resp.Header, nil
}

// rejected recognises every way the server refuses a token: 401, 203 with a
// sign-in page, a redirect to the sign-in page, or that page itself with 200.
func rejected(resp *http.Response) bool {
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusNonAuthoritativeInfo, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect:
		return true
	}
	mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	return mt == "text/html" && resp.StatusCode < 300
}

// wrapMissing turns a 404 into a reasoned error; other errors pass through.
func wrapMissing(err error, repo core.RepoName, what string) error {
	key := missingKey(err)
	if _, ok := errors.AsType[*notFoundError](err); !ok {
		return err
	}
	switch {
	case strings.Contains(key, "GitUnresolvableToCommit"), strings.Contains(key, "GitCommitDoesNotExist"), strings.Contains(key, "GitVersionDescriptor"):
		return core.Wrap(core.ReasonRefNotFound, err, "%s is not in repository %s", what, repo)
	case strings.Contains(key, "PullRequestNotFound"):
		return core.Wrap(core.ReasonNotFound, err, "%s does not exist in repository %s", what, repo)
	case strings.Contains(key, "RepositoryNotFound"):
		return core.Wrap(core.ReasonNotFound, err, "repository %s does not exist on the Git host, or the token may not read it", repo)
	}
	// A proxy or a wrong base URL also answers 404. That says nothing about the repository.
	return core.Wrap(core.ReasonGitUnavailable, err, "read %s of repository %s", what, repo)
}

func prName(n int) string { return fmt.Sprintf("pull request %d", n) }
