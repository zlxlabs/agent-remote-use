package exec

import execdecl "github.com/zlxlabs/agent-remote-use/adapter/exec/decl"

// OutputCapture shares exec's inline and overflow-file contract with other adapters.
type OutputCapture struct{ writer *cappedWriter }

func NewOutputCapture(path string) *OutputCapture {
	return &OutputCapture{writer: newCappedWriter(path, execdecl.StreamCap)}
}

func (c *OutputCapture) Write(p []byte) (int, error) { return c.writer.Write(p) }
func (c *OutputCapture) Close() error                { return c.writer.close() }
func (c *OutputCapture) String() string              { return c.writer.buffered() }
func (c *OutputCapture) TotalBytes() int64           { return c.writer.total }

func (c *OutputCapture) OverflowPath() string {
	if !c.writer.overflowed() {
		return ""
	}
	return c.writer.path
}
