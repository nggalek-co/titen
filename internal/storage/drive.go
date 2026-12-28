package storage

import "time"

func (s *Store) MarkDriveVerified(id, checksum string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.meeting(id)
	if err != nil {
		return err
	}
	now := time.Now()
	m.DriveChecksum = checksum
	m.DriveVerifiedAt = &now
	return s.update(m)
}

func (s *Store) FinishDriveCleanup(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.meeting(id)
	if err != nil {
		return err
	}
	m.DriveArchive = false
	return s.update(m)
}
