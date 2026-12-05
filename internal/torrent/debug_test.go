package torrent

import (
	"fmt"
	"strings"
	"time"
)

// peerStates describes every peer from this session's side, for test failures.
func (s *Session) peerStates() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var b strings.Builder
	fmt.Fprintf(&b, " need=%d haveCount=%d pieces=%d completed=%v want=%v", s.need, s.haveCount, len(s.pieces), s.completed, s.want != nil)
	for p := range s.peers {
		fmt.Fprintf(&b, "\n    %s: amChoking=%v amInterested=%v peerChoking=%v peerInterested=%v reqs=%d reqq=%d pipeline=%d upQueued=%d lastData=%s snubbed=%v down=%d up=%d haveN=%d haveAll=%v haveNone=%v",
			p.addr, p.amChoking, p.amInterested, p.peerChoking, p.peerInterested, len(p.reqs), p.reqq, p.pipeline, p.upQueued.Load(),
			time.Since(p.lastData).Round(time.Millisecond), p.snubbed, p.down.Load(), p.up.Load(), p.haveN, p.haveAll, p.haveNone)
	}
	return b.String()
}
