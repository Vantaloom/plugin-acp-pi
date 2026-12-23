package bridge

import (
	"fmt"
	"strings"

	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
)

// pi folds a relayed conversation that is larger than the model's window by itself, but it writes the summary in one
// request: a conversation whose words alone do not fit can neither be read nor folded, and every message fails.

const (
	// defaultPiWindow is the window pi assumes for a model without one.
	defaultPiWindow = 128_000
	// piSummaryToolOutput is how much of a tool result pi gives its summary request.
	piSummaryToolOutput = 2000
	// relayBytesPerToken errs on the full side for every script (a Chinese character is 3 bytes, about one token).
	relayBytesPerToken = 3
)

// FitRounds leaves out the oldest rounds pi could not even summarize with this window, and says so in their place.
func FitRounds(rounds []*acphostv1.CanonicalRound, windowTokens uint64) []*acphostv1.CanonicalRound {
	if windowTokens == 0 {
		windowTokens = defaultPiWindow
	}
	size := func(r *acphostv1.CanonicalRound) (n int) {
		for _, it := range r.GetItems() {
			n += len(it.GetText()) + len(it.GetArgumentsJson()) + min(len(it.GetOutputText()), piSummaryToolOutput)
		}
		return n
	}
	room := int(windowTokens) * relayBytesPerToken
	// The summary of an earlier compaction stands for everything before it: it always stays.
	var kept []*acphostv1.CanonicalRound
	if len(rounds) > 0 && len(rounds[0].GetItems()) > 0 && strings.HasPrefix(rounds[0].GetItems()[0].GetText(), "<compacted_context_summary>") {
		kept, rounds = rounds[:1:1], rounds[1:]
		room -= size(kept[0])
	}
	from := len(rounds)
	for from > 0 {
		if room -= size(rounds[from-1]); room < 0 && from < len(rounds) {
			break
		}
		from--
	}
	if from == 0 {
		return append(kept, rounds...)
	}
	note := fmt.Sprintf("<earlier_conversation>\n%d older rounds of this conversation do not fit this model's context window and were left out. "+
		"Vantaloom still has them: read them with its session tools if something in them is needed.\n</earlier_conversation>", from)
	first := &acphostv1.CanonicalRound{Items: []*acphostv1.CanonicalTurnItem{{Kind: "user", Text: note}}}
	return append(append(kept, first), rounds[from:]...)
}
