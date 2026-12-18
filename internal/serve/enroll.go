package serve

import (
	"encoding/json"
	"net/http"
	"sync/atomic"

	"github.com/actions-fyi/hvmc/internal/pki"
)

// errNotLeader is the refusal of a replica that is not the leader.
const errNotLeader = "this coordinator replica is not the leader; retry"

// enrollGate serves the enrollment endpoint on the leader only: the CA is
// loaded in the leader sequence and its key signs on one replica. Other
// replicas, and the leader before its CA is loaded, answer 503 with an
// EnrollErrorResponse; the facade Service routes to the leader anyway.
type enrollGate struct {
	h atomic.Pointer[pki.EnrollHandler]
}

func (g *enrollGate) set(h *pki.EnrollHandler) { g.h.Store(h) }

func (g *enrollGate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h := g.h.Load(); h != nil {
		h.ServeHTTP(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Retry-After", "5")
	w.WriteHeader(http.StatusServiceUnavailable)
	_ = json.NewEncoder(w).Encode(pki.EnrollErrorResponse{Error: errNotLeader})
}
