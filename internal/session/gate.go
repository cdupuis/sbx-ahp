package session

import "io"

// gatedReader blocks reads until open is called. The ACP SDK starts reading
// inside its constructor, before the connection and its logger are set up.
type gatedReader struct {
	r    io.Reader
	gate chan struct{}
}

func newGatedReader(r io.Reader) *gatedReader {
	return &gatedReader{r: r, gate: make(chan struct{})}
}

func (g *gatedReader) open() { close(g.gate) }

func (g *gatedReader) Read(p []byte) (int, error) {
	<-g.gate
	return g.r.Read(p)
}
