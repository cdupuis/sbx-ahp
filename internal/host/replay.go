package host

const (
	replayMaxEnvelopes = 10000
	replayMaxBytes     = 8 << 20
)

type replayEntry struct {
	seq     int64
	channel string
	data    []byte // the encoded envelope
}

// replayBuffer keeps the most recent envelopes, bounded by count and by the
// total size of their encoding.
type replayBuffer struct {
	entries    []replayEntry
	bytes      int
	maxEntries int
	maxBytes   int
}

func newReplayBuffer() *replayBuffer {
	return &replayBuffer{maxEntries: replayMaxEnvelopes, maxBytes: replayMaxBytes}
}

func (r *replayBuffer) add(e replayEntry) {
	r.entries = append(r.entries, e)
	r.bytes += len(e.data)
	drop := 0
	for len(r.entries)-drop > r.maxEntries || (r.bytes > r.maxBytes && len(r.entries)-drop > 1) {
		r.bytes -= len(r.entries[drop].data)
		drop++
	}
	if drop > 0 {
		r.entries = append(r.entries[:0:0], r.entries[drop:]...)
	}
}

// covers reports whether every envelope after lastSeen up to current is
// still buffered.
func (r *replayBuffer) covers(lastSeen, current int64) bool {
	if lastSeen > current {
		return false
	}
	if lastSeen == current {
		return true
	}
	if len(r.entries) == 0 {
		return false
	}
	return lastSeen >= r.entries[0].seq-1
}

// after returns the envelopes after lastSeen whose channel is in channels.
func (r *replayBuffer) after(lastSeen int64, channels map[string]bool) [][]byte {
	var out [][]byte
	for _, e := range r.entries {
		if e.seq > lastSeen && channels[e.channel] {
			out = append(out, e.data)
		}
	}
	return out
}
