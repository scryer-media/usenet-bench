package downloadoff

import (
	"fmt"
	"math/rand"
	"sort"
	"time"
)

// ShuffleEntries returns the entries in a stable shuffled order: sorted by id
// first, so the manifest's line order does not matter, then shuffled by seed.
// The same seed and the same set of ids give the same order on every rig.
func ShuffleEntries(entries []Entry, seed int64) []Entry {
	ordered := append([]Entry(nil), entries...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].ID < ordered[j].ID })
	random := rand.New(rand.NewSource(seed)) // #nosec G404 -- a recorded schedule, not security.
	random.Shuffle(len(ordered), func(i, j int) { ordered[i], ordered[j] = ordered[j], ordered[i] })
	return ordered
}

// The two halves of the shuffled order, and the whole of it: what a
// one-queue run gives every entry in place of a half.
const (
	HalfA     = "A"
	HalfB     = "B"
	HalfWhole = "all"
)

// HalfOf places the entry at index in the shuffled order: even positions are
// half A, odd ones half B. Parity keeps the halves even and fixed whatever
// --limit or --only picks out of the order.
func HalfOf(index int) string {
	if index%2 == 0 {
		return HalfA
	}
	return HalfB
}

// HalfAt is the half of the entry at index for this kind of run: its parity,
// or the whole order when the run is one queue.
func HalfAt(index int, oneQueue bool) string {
	if oneQueue {
		return HalfWhole
	}
	return HalfOf(index)
}

// Phase is one client running one half of the order as a full queue.
type Phase struct {
	Number int    `json:"number"`
	Client string `json:"client"`
	Half   string `json:"half"`
	// Rerun numbers a rerun: one client over chosen entries, stored apart
	// from the four phases. Number is zero then.
	Rerun int `json:"rerun,omitempty"`
}

// label names the phase's directories and profile: phase-<n>-<client>, or
// rerun-<n>-<client>.
func (p Phase) label() string {
	if p.Rerun > 0 {
		return fmt.Sprintf("rerun-%d-%s", p.Rerun, p.Client)
	}
	return fmt.Sprintf("phase-%d-%s", p.Number, p.Client)
}

// title names the phase in the log.
func (p Phase) title() string {
	if p.Rerun > 0 {
		return fmt.Sprintf("rerun %d", p.Rerun)
	}
	return fmt.Sprintf("phase %d", p.Number)
}

// PlanPhases returns the four phases: the first client on half A, the second
// on A, the second on B, the first on B. Each client goes first on one half,
// so neither always follows the other into a provider's warm cache.
//
// A single-client run (a baseline of one client, or one client against a
// stored baseline) runs that client on half A, then half B: the halves in
// the order the two-client run gives them to it when it goes first.
//
// A one-queue run is a single client given the whole order as one queue, in
// one phase.
func PlanPhases(clients []string, oneQueue bool) []Phase {
	if oneQueue {
		return []Phase{{Number: 1, Client: clients[0], Half: HalfWhole}}
	}
	if len(clients) == 1 {
		return []Phase{
			{Number: 1, Client: clients[0], Half: HalfA},
			{Number: 2, Client: clients[0], Half: HalfB},
		}
	}
	return []Phase{
		{Number: 1, Client: clients[0], Half: HalfA},
		{Number: 2, Client: clients[1], Half: HalfA},
		{Number: 3, Client: clients[1], Half: HalfB},
		{Number: 4, Client: clients[0], Half: HalfB},
	}
}

// ClientOrderForHalf is who ran a half first.
func ClientOrderForHalf(half string, clients []string) []string {
	if len(clients) == 1 {
		return []string{clients[0]}
	}
	if half == HalfA {
		return []string{clients[0], clients[1]}
	}
	return []string{clients[1], clients[0]}
}

// TimeoutPolicy sizes a job's bound to its release.
type TimeoutPolicy struct {
	// Floor is the bound for an empty release: client start-up of the job,
	// verification, repair and unpack of a small post.
	Floor time.Duration
	// MinBytesPerSecond is the slowest download rate still counted as
	// finishing; the release's size at this rate is added to the floor.
	MinBytesPerSecond int64
}

// JobTimeout is Floor plus the release's size at MinBytesPerSecond.
func (p TimeoutPolicy) JobTimeout(sizeBytes int64) time.Duration {
	timeout := p.Floor
	if p.MinBytesPerSecond > 0 && sizeBytes > 0 {
		timeout += time.Duration(float64(sizeBytes) / float64(p.MinBytesPerSecond) * float64(time.Second)).Round(time.Second)
	}
	return timeout
}
