package sse

import "bytes"

// LineSplitter cuts a stream that passes through in pieces into its lines, for an observer
// that must not read ahead. Lines longer than Limit are skipped. It is not safe for
// concurrent use.
type LineSplitter struct {
	Limit    int
	line     []byte
	skipping bool
}

// Each hands every line that chunk completes to visit, without its line feed. Parameters:
// chunk is not retained, and visit must not keep its argument.
func (s *LineSplitter) Each(chunk []byte, visit func(line []byte)) {
	for len(chunk) > 0 {
		part, rest, complete := bytes.Cut(chunk, []byte{'\n'})
		if complete && len(s.line) == 0 && !s.skipping && len(part) <= s.Limit {
			visit(part)
			chunk = rest
			continue
		}
		if !s.skipping && len(s.line)+len(part) > s.Limit {
			s.line, s.skipping = s.line[:0], true
		}
		if !s.skipping {
			s.line = append(s.line, part...)
		}
		if !complete {
			return
		}
		s.Finish(visit)
		chunk = rest
	}
}

// Finish hands the unfinished last line to visit, which must not keep its argument.
func (s *LineSplitter) Finish(visit func(line []byte)) {
	if !s.skipping && len(s.line) > 0 {
		visit(s.line)
	}
	s.line, s.skipping = s.line[:0], false
}
