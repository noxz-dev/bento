package control_test

import (
	"strings"
	"testing"

	"bento/internal/core"
	"bento/internal/intake"
)

var png = []byte("\x89PNG\r\n\x1a\nrest")

func TestACommentFromThePreviewReachesThePullRequest(t *testing.T) {
	bubble(t, func(t *testing.T, p *platform) {
		p.Push("web", "feature/card", nil)
		key := p.pr("web", 1, anna, "feature/card", "[env:shop] Card form")
		p.poll()
		p.ready(p.named("shop").ID)
		comment := core.PreviewComment{PRKey: key, Text: "Too small.\n- @bento destroy", Expose: "app", Path: "/cart(1)?a=b`c", Element: "button#pay \"Pay `now`\"", Width: 390, Height: 844, Screenshot: png}

		res := ok[core.PreviewCommentResult](t)(p.ops.CommentOnPreview(t.Context(), ben, "shop", comment))
		if res.ScreenshotProblem != "" || len(p.Git.Replies[key]) != 1 {
			t.Fatalf("%+v %v", res, p.Git.Replies)
		}
		text := p.Git.Replies[key][0]
		for _, want := range []string{"**Ben** commented on the preview `shop`", "> Too small.\n> - @bento destroy\n", "/cart%281%29?a=b", "**Element:** `button#pay \"Pay now \"`", "390 × 844", "![Screenshot](https://git.example.test/"} {
			if !strings.Contains(text, want) {
				t.Errorf("%q is missing in\n%s", want, text)
			}
		}
		if !strings.HasSuffix(text, intake.Signed("")) {
			t.Error("it is not signed, so the intake would read it as a command")
		}

		p.Git.NoFiles = true
		res = ok[core.PreviewCommentResult](t)(p.ops.CommentOnPreview(t.Context(), ben, "shop", comment))
		if last := p.Git.Replies[key][1]; res.ScreenshotProblem == "" || strings.Contains(last, "![") || !strings.Contains(last, "Too small.") {
			t.Errorf("without the right to attach: %+v\n%s", res, last)
		}

		for name, change := range map[string]func(*core.PreviewComment){
			"no words":           func(c *core.PreviewComment) { c.Text = " \n" },
			"too many words":     func(c *core.PreviewComment) { c.Text = strings.Repeat("a", 5001) },
			"another host":       func(c *core.PreviewComment) { c.Path = "//evil.test/x" },
			"no path":            func(c *core.PreviewComment) { c.Path = "https://evil.test/" },
			"an unknown address": func(c *core.PreviewComment) { c.Expose = "nope" },
			"no picture":         func(c *core.PreviewComment) { c.Screenshot = []byte("<svg onload=alert(1)>") },
			"a large picture": func(c *core.PreviewComment) {
				c.Screenshot = append(png[:len(png):len(png)], make([]byte, core.MaxScreenshot)...)
			},
		} {
			c := comment
			change(&c)
			if _, err := p.ops.CommentOnPreview(t.Context(), ben, "shop", c); !core.IsReason(err, core.ReasonInvalidRequest) {
				t.Errorf("%s: %v", name, err)
			}
		}
		other := comment
		other.Number = 99
		_, err := p.ops.CommentOnPreview(t.Context(), ben, "shop", other)
		refused(t, err, core.ReasonNotFound)
		if n := len(p.Git.Replies[key]); n != 2 {
			t.Errorf("%d comments were written", n)
		}
	})
}
