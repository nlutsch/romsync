package server

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const activityLimit = 100

type deviceEvent struct {
	Time     time.Time `json:"time"`
	Kind     string    `json:"kind"`
	Path     string    `json:"path"`
	Conflict bool      `json:"conflict,omitempty"`
}

type deviceActivity struct {
	LastActivity time.Time     `json:"last_activity,omitempty"`
	Events       []deviceEvent `json:"events"`
}

type activityState struct {
	deviceActivity
	streams   int
	lastWrite time.Time
	loadErr   error
	writeErr  error
}

type activityTracker struct {
	mu      sync.Mutex
	devices map[string]*activityState
}

func (s *Server) activityState(id string) *activityState {
	if state := s.activity.devices[id]; state != nil {
		return state
	}
	state := &activityState{}
	err := readJSON(s.state, filepath.Join("activity", id+".json"), &state.deviceActivity)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		state.loadErr = err
		s.log.Error("device activity could not be loaded", "device", id, "error", err)
	}
	s.activity.devices[id] = state
	return state
}

func (s *Server) saveActivity(id string, state *activityState) {
	if state.loadErr != nil {
		return
	}
	if err := writeJSON(s.state, filepath.Join("activity", id+".json"), state.deviceActivity); err != nil {
		state.writeErr = err
		s.log.Error("device activity could not be saved", "device", id, "error", err)
		return
	}
	state.lastWrite = time.Now()
	state.writeErr = nil
}

func (s *Server) touchDevice(id string) {
	s.activity.mu.Lock()
	defer s.activity.mu.Unlock()
	state := s.activityState(id)
	state.LastActivity = time.Now().UTC()
	if time.Since(state.lastWrite) >= 30*time.Second {
		s.saveActivity(id, state)
	}
}

func (s *Server) startDeviceStream(id string) {
	s.activity.mu.Lock()
	defer s.activity.mu.Unlock()
	state := s.activityState(id)
	state.streams++
	state.LastActivity = time.Now().UTC()
	if time.Since(state.lastWrite) >= 30*time.Second {
		s.saveActivity(id, state)
	}
}

func (s *Server) endDeviceStream(id string, persist bool) {
	s.activity.mu.Lock()
	defer s.activity.mu.Unlock()
	state := s.activityState(id)
	state.streams--
	state.LastActivity = time.Now().UTC()
	if persist || time.Since(state.lastWrite) >= 30*time.Second {
		s.saveActivity(id, state)
	}
}

func (s *Server) recordDeviceEvent(id, kind, path string, conflict bool) {
	s.activity.mu.Lock()
	defer s.activity.mu.Unlock()
	state := s.activityState(id)
	now := time.Now().UTC()
	state.LastActivity = now
	state.Events = append(state.Events, deviceEvent{Time: now, Kind: kind, Path: path, Conflict: conflict})
	if len(state.Events) > activityLimit {
		state.Events = append([]deviceEvent(nil), state.Events[len(state.Events)-activityLimit:]...)
	}
	s.saveActivity(id, state)
}

func (s *Server) deviceActivitySnapshot(id string) (deviceActivity, bool, bool) {
	s.activity.mu.Lock()
	defer s.activity.mu.Unlock()
	state := s.activityState(id)
	result := state.deviceActivity
	result.Events = append([]deviceEvent{}, state.Events...)
	return result, state.streams > 0, state.loadErr != nil || state.writeErr != nil
}
