package serve

import (
	"sync"

	"github.com/actions-fyi/hvmc/internal/agentclient"
	"github.com/actions-fyi/hvmc/internal/ledger"
)

// ledgerSink is the tracker's LedgerSink across the ledger rebuild: until
// the ledger exists it records what the tracker reports, so the rebuild
// sees fresh agent data (DESIGN §3.5); afterwards it forwards to the ledger.
type ledgerSink struct {
	mu     sync.Mutex
	led    *ledger.Ledger
	obs    []ledger.Observation
	states map[ledger.AgentName]ledger.AgentState
}

var _ agentclient.LedgerSink = (*ledgerSink)(nil)

func (s *ledgerSink) SetAgentState(agent ledger.AgentName, st ledger.AgentState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.led != nil {
		s.led.SetAgentState(agent, st)
		return
	}
	if s.states == nil {
		s.states = map[ledger.AgentName]ledger.AgentState{}
	}
	s.states[agent] = st
}

func (s *ledgerSink) Observe(o ledger.Observation) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.led != nil {
		s.led.Observe(o)
		return
	}
	s.obs = append(s.obs, o)
}

// rebuild builds the ledger with build from the recorded observations,
// applies the recorded agent states and forwards from then on. Calls the
// tracker makes meanwhile wait, so nothing is lost between the two.
func (s *ledgerSink) rebuild(build func(obs []ledger.Observation) *ledger.Ledger) *ledger.Ledger {
	s.mu.Lock()
	defer s.mu.Unlock()
	led := build(s.obs)
	for agent, st := range s.states {
		led.SetAgentState(agent, st)
	}
	s.led, s.obs, s.states = led, nil, nil
	return led
}

// emitter is the tracker's EventEmitter regarding the current HostConfig;
// set replaces the target when the HostConfig is recreated (a new UID), so
// events never regard a deleted object. Without a target events are
// dropped.
type emitter struct {
	mu     sync.Mutex
	target agentclient.EventEmitter
}

var _ agentclient.EventEmitter = (*emitter)(nil)

func (e *emitter) Emit(ev agentclient.Event) {
	e.mu.Lock()
	t := e.target
	e.mu.Unlock()
	if t != nil {
		t.Emit(ev)
	}
}

func (e *emitter) set(t agentclient.EventEmitter) {
	e.mu.Lock()
	e.target = t
	e.mu.Unlock()
}
