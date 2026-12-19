package sessions

// Workers is how many sessions have a worker goroutine: the ones with
// something left to send, and the active ones.
func (s *Sender) Workers() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.workers)
}
