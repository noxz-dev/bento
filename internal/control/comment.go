package control

import (
	"cmp"
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"unicode"

	"bento/internal/core"
	"bento/internal/intake"
	"bento/internal/reconciler/plan"
	"bento/internal/resolver"
	"bento/internal/urls"
)

const (
	maxComment = 5000 // characters
	maxPath    = 2000
	maxElement = 200
)

// CommentOnPreview writes a comment under the token of bento, so it names the
// person and quotes them. The page address is built from what bento knows: only
// the path comes from the request.
func (s *Service) CommentOnPreview(ctx context.Context, actor core.Identity, env string, c core.PreviewComment) (core.PreviewCommentResult, error) {
	var none core.PreviewCommentResult
	if err := s.changing(actor, false); err != nil {
		return none, err
	}
	c.Text = strings.TrimSpace(c.Text)
	if c.Text == "" || len([]rune(c.Text)) > maxComment {
		return none, invalid("a comment has between 1 and %d characters", maxComment)
	}
	ending, err := imageKind(c.Screenshot)
	if err != nil {
		return none, err
	}
	e, err := s.find(ctx, actor, env)
	if err != nil {
		return none, err
	}
	if actor.Kind == core.IdentityAgent {
		if err := need(e, actor); err != nil {
			return none, err
		}
	}
	member, ok := e.Layers.Members[c.PRKey.String()]
	if !ok || member.State != core.PROpen {
		return none, core.Errorf(core.ReasonNotFound, "%s is not an open pull request of %s", c.PRKey, e.Name)
	}
	rev, err := s.Store.Revision(ctx, e.ID, cmp.Or(e.Applied.StartedRev, e.Revision))
	if err != nil {
		return none, err
	}
	page, err := s.pageOf(e, rev, c)
	if err != nil {
		return none, err
	}

	res := core.PreviewCommentResult{URL: member.URL}
	picture := ""
	if ending != "" {
		id := make([]byte, 8)
		if _, err := io.ReadFull(s.Rand, id); err != nil {
			return none, core.Wrap(core.ReasonInternal, err, "name the screenshot")
		}
		if picture, err = s.Provider.Attach(ctx, c.PRKey, "preview-"+hex.EncodeToString(id)+ending, c.Screenshot); err != nil {
			// The words matter more than the picture.
			s.Log.WarnContext(ctx, "attach a screenshot", "env", e.Name, "pull_request", c.PRKey.String(), "error", err)
			res.ScreenshotProblem = plan.Message(err)
		}
	}
	text := commentText(actor, e, rev, c, member, page, picture)
	if err := s.Provider.Reply(ctx, c.PRKey, "", intake.Signed(text)); err != nil {
		return none, err
	}
	return res, s.Store.AppendEvent(ctx, core.Event{Type: "action", Env: e.ID, EnvName: e.Name, Actor: actor.String(), State: e.State, Revision: e.Revision, Message: "Commented on " + c.PRKey.String() + " from the preview"})
}

func imageKind(b []byte) (ending string, err error) {
	if len(b) == 0 {
		return "", nil
	}
	if len(b) > core.MaxScreenshot {
		return "", invalid("the screenshot is larger than %d KB", core.MaxScreenshot>>10)
	}
	switch http.DetectContentType(b) {
	case "image/png":
		return ".png", nil
	case "image/jpeg":
		return ".jpg", nil
	}
	return "", invalid("the screenshot is neither a PNG nor a JPEG")
}

// pageOf is the address of the page, always on a hostname of the environment.
func (s *Service) pageOf(e core.Environment, rev core.Revision, c core.PreviewComment) (string, error) {
	known := false
	for _, x := range plan.Exposes(rev) {
		known = known || x.Name == c.Expose
	}
	if !known {
		return "", invalid("%s has no address named %q", e.Name, c.Expose)
	}
	path, err := url.Parse(c.Path)
	if err != nil || len(c.Path) > maxPath || !strings.HasPrefix(c.Path, "/") || path.Host != "" || path.Scheme != "" {
		return "", invalid("path must be the path of a page, beginning with a slash")
	}
	// Written by url.URL, so it holds no character that ends a Markdown link but
	// parentheses.
	return urls.Environment(s.Config(), c.Expose, e.Name) + strings.NewReplacer("(", "%28", ")", "%29", "<", "%3C", ">", "%3E").Replace(path.String()), nil
}

func commentText(actor core.Identity, e core.Environment, rev core.Revision, c core.PreviewComment, member core.Member, page, picture string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "**%s** commented on the preview `%s`:\n\n", label(cmp.Or(actor.Name, actor.ID)), e.Name)
	for line := range strings.Lines(c.Text) {
		// A quote keeps the words of a person apart from those of bento, and no
		// line of it can look like a command.
		fmt.Fprintf(&b, "> %s\n", strings.TrimRight(line, "\r\n"))
	}
	fmt.Fprintf(&b, "\n**Page:** [`%s`](%s)", oneLine(c.Path), page)
	if c.Element != "" {
		fmt.Fprintf(&b, "  \n**Element:** `%s`", oneLine(c.Element))
	}
	commit := member.Head
	for _, pin := range rev.Components {
		if pin.Source == resolver.MemberSource(c.PRKey) {
			commit = pin.Commit // what the reviewer saw
			break
		}
	}
	fmt.Fprintf(&b, "  \n**Commit:** `%s`", commit.Short())
	if c.Width > 0 && c.Height > 0 {
		fmt.Fprintf(&b, "  \n**Window:** %d × %d", c.Width, c.Height)
	}
	if picture != "" {
		fmt.Fprintf(&b, "\n\n![Screenshot](%s)", picture)
	}
	return b.String()
}

// oneLine makes a value of a page fit for Markdown code.
func oneLine(s string) string {
	s = strings.Join(strings.FieldsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) || r == '`' }), " ")
	if r := []rune(s); len(r) > maxElement {
		return string(r[:maxElement-1]) + "…"
	}
	return s
}

// label makes a name fit for Markdown text.
func label(s string) string {
	return strings.NewReplacer("*", "", "_", "\\_", "`", "", "[", "", "]", "", "<", "", ">", "").Replace(oneLine(s))
}
