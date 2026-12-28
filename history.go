package main

import "slices"

// maxHistory is how many images of the tag the agent keeps to know a roll back.
const maxHistory = 20

// remember starts the history on the first run.
func (s *state) remember(booted string) {
	if s.Target.To == "" && len(s.History) == 0 && booted != "" {
		s.History = []string{booted}
	}
}

// visit adds the new image of the tag to the history. A roll back takes away the images it went back from.
func (s *state) visit(m move) {
	if i := slices.Index(s.History, m.To); i >= 0 {
		s.History = s.History[:i]
	}
	s.History = append(s.History, m.To)
	s.History = s.History[max(0, len(s.History)-maxHistory):]
}

// reject marks an image that failed here. It leaves the history, so the health check runs again if the tag returns to it.
func (s *state) reject(digest string) {
	s.Rejected = digest
	s.History = slices.DeleteFunc(s.History, func(d string) bool { return d == digest })
}

// accept ends the mark of an image that passed its health check after all.
func (s *state) accept(digest string) {
	if s.Rejected != digest {
		return
	}
	s.Rejected = ""
	if s.Target.To == digest {
		s.visit(s.Target)
	}
}
