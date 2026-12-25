package core

// MaxScreenshot bounds a screenshot, so that it fits into a request of the API.
const MaxScreenshot = 700 << 10

// PreviewComment is what a reviewer says about a page of an environment. It
// becomes a comment on one of its pull requests. Everything but Text and
// Screenshot comes from a page that branch code controls.
type PreviewComment struct {
	PRKey
	Text    string `json:"text"`
	Expose  string `json:"expose"`            // name of the address, such as app
	Path    string `json:"path"`              // of the page, with query and fragment
	Element string `json:"element,omitempty"` // what was pointed at, in words
	Width   int    `json:"width,omitempty"`   // of the window, in CSS pixels
	Height  int    `json:"height,omitempty"`
	// Screenshot is a PNG or JPEG.
	Screenshot []byte `json:"screenshot,omitempty"`
}

type PreviewCommentResult struct {
	URL string `json:"url,omitempty"` // of the pull request
	// ScreenshotProblem says why the comment went out without its screenshot.
	ScreenshotProblem string `json:"screenshot_problem,omitempty"`
}
