package exec

import execdecl "github.com/zlxlabs/agent-remote-use/adapter/exec/decl"

// OutputCapture shares exec's inline and overflow-file contract with other adapters.
type OutputCapture struct{ writer *cappedWriter }

func NewOutputCapture(path, completePath string) *OutputCapture {
	w := newCappedWriter(path, execdecl.StreamCap)
	w.completePath = completePath
	return &OutputCapture{writer: w}
}

func (c *OutputCapture) Write(p []byte) (int, error) { return c.writer.Write(p) }
func (c *OutputCapture) Close() error                { return c.writer.close() }
func (c *OutputCapture) InlineText() string          { return c.writer.inlineText() }
func (c *OutputCapture) TotalBytes() int64           { return c.writer.total }

func (c *OutputCapture) CompleteFilePath() string { return c.writer.completeFilePath() }
func (c *OutputCapture) OverflowPath() string {
	if !c.writer.overflowed() {
		return ""
	}
	return c.writer.path
}
