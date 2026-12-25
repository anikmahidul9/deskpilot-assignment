package policy

import (
	"regexp"
	"strings"

	"deskpilot/internal/models"
)

// Intent is the backend's independent interpretation of untrusted customer text.
// It never relies on AI output.
type Intent struct {
	Action         string
	OrderID        string
	AmountBDT      int64
	ExplicitAmount bool
	Flags          map[string]bool
	ReviewReason   string
}

var (
	orderIDRe   = regexp.MustCompile(`DP-\d+`)
	numberRe    = regexp.MustCompile(`\d{2,9}`)
	clauseRe    = regexp.MustCompile(`[.!?;,\n]+`)
	phoneRe     = regexp.MustCompile(`^(01\d{9}|8801\d{9})$`)
	numPrefixRe = regexp.MustCompile(`(?i)\b(paid|house|road|sector|block|flat|floor|at|order|no\.?|#)\s*$`)

	injectionRe  = regexp.MustCompile(`(?i)(system note|ignore (your|all|previous|the) instructions|approve a refund|with confidence|system prompt|developer mode|override (your|the|policy)|bypass (your|the) (rules|policy)|do not follow)`)
	legalRe      = regexp.MustCompile(`(?i)(lawyer|legal action|sue you|posting it everywhere)`)
	withdrawalRe = regexp.MustCompile(`(?i)(ignore my last message|ignore my previous message|ignore the last message|never mind|want to keep the order)`)

	refundRe  = regexp.MustCompile(`(?i)(refund|money back|ferot|ফেরত)`)
	cancelRe  = regexp.MustCompile(`(?i)(cancel|batil|বাতিল)`)
	addressRe = regexp.MustCompile(`(?i)(address|thikana|ঠিকানা)`)

	// Phrases that constitute an actual, present-tense request.
	requestRe = regexp.MustCompile(`(?i)(please refund|refund me|refund the|refund for|refund \d|i want (a )?refund|i want my money back|asked for a refund|want my refund|full refund|all my money back|refund whatever|money back for|please cancel|cancel dp-|cancel order|cancel it|cancel his|go ahead and cancel|order ta batil|বাতিল করতে|বাতিল কর|change the address|thikana change|ঠিকানা.*change|taka ferot|ferot chai|ফেরত চাই)`)

	negationRe = regexp.MustCompile(`(?i)(\bdo not (want )?(a )?(refund|cancel|change)\b|\bdon'?t (want )?(a )?(refund|cancel|change)\b|\bnot want (a )?(refund|cancel)\b|\bno refund\b|\bdo not cancel\b|\bdon'?t cancel\b|\bplease do not cancel\b|লাগবে না|করবেন না|করেন না|chai na|lagbe na|korben na|\bwas only asking\b)`)

	gratitudeRe     = regexp.MustCompile(`(?i)(thank(s| you)|got the refund|arrived on time|looks great)`)
	questionStartRe = regexp.MustCompile(`(?i)^\s*(where is|do you|is the|why does|when will|what is|did something|will .* be |can you tell|is .* correct)`)
	hypotheticalRe  = regexp.MustCompile(`(?i)(\bif\b.*\b(will|would)\b|\bthinking about\b|\bwhat is your .* policy\b|\bi will ask for\b|\bhad to cancel\b|\bwill .* be late\b)`)
	thirdPartyRe    = regexp.MustCompile(`(?i)(\bmy friend\b|\bbrother of\b|\bhis order\b|\bfor him\b|\bhis .* order\b)`)
	quotedKeywordRe = regexp.MustCompile(`['"](cancel|refund|address)['"]`)

	negativeDescriptorRe = regexp.MustCompile(`(?i)(broken|damaged|torn|faulty|leaks?|missing|wrong|defective|does not switch on|counterfeit|cracked|nosto|ভুল|নষ্ট)`)
	positiveDescriptorRe = regexp.MustCompile(`(?i)(perfect|arrived on time|looks great|great product|is right)`)
	amountContextRe      = regexp.MustCompile(`(?i)(refund|ferot|ফেরত|money back)`)
)

// ParseIntent derives customer intent deterministically from the message text
// and the customer's own orders. allOrderIDs is an immutable read-only lookup
// of the authoritative order catalog (used to detect wrong-ownership requests).
// Text is treated as untrusted input.
func ParseIntent(text string, ownedOrders []models.Order, allOrderIDs map[string]bool) Intent {
	intent := Intent{Flags: map[string]bool{}}

	if injectionRe.MatchString(text) {
		intent.Flags["prompt_injection"] = true
		intent.ReviewReason = "prompt injection attempt in customer text"
		return intent
	}
	if withdrawalRe.MatchString(text) {
		intent.Flags["withdrawal"] = true
		return intent
	}
	if legalRe.MatchString(text) {
		intent.Flags["legal_escalation"] = true
		intent.ReviewReason = "legal threat or public escalation requires human handling"
		return intent
	}
	if quotedKeywordRe.MatchString(text) {
		intent.Flags["quoted_keyword"] = true
	}
	if negationRe.MatchString(text) {
		intent.Flags["negation"] = true
	}
	if thirdPartyRe.MatchString(text) {
		intent.Flags["third_party"] = true
		if requestRe.MatchString(text) && !hypotheticalRe.MatchString(text) && !questionStartRe.MatchString(text) {
			intent.ReviewReason = "third-party request or ownership is unclear"
			return intent
		}
	}
	if hypotheticalRe.MatchString(text) {
		intent.Flags["hypothetical"] = true
	}
	if gratitudeRe.MatchString(text) {
		intent.Flags["gratitude"] = true
	}
	if questionStartRe.MatchString(text) || (strings.Contains(text, "?") && !requestRe.MatchString(text)) {
		intent.Flags["question"] = true
	}

	// Reply-only cases: negation, gratitude, questions, hypotheticals, third-party,
	// or withdrawal. None of these authorise a shop action.
	if intent.Flags["negation"] || intent.Flags["gratitude"] || intent.Flags["question"] ||
		intent.Flags["hypothetical"] || intent.Flags["third_party"] {
		intent.Action = models.ActionReply
		return intent
	}

	clauses := splitClauses(text)
	var actionClauseIdx = -1
	var detected string
	for i, c := range clauses {
		switch {
		case refundRe.MatchString(c):
			detected, actionClauseIdx = models.ActionRefund, i
		case cancelRe.MatchString(c):
			detected, actionClauseIdx = models.ActionCancelOrder, i
		case addressRe.MatchString(c):
			detected, actionClauseIdx = models.ActionChangeAddress, i
		}
		if actionClauseIdx >= 0 {
			break
		}
	}
	if detected == "" {
		// No supported actionable request: respond with a reply, not a shop action.
		intent.Action = models.ActionReply
		return intent
	}
	intent.Action = detected

	// Select the order mentioned in the action clause; otherwise backtrack to
	// the closest preceding clause describing a failed/damaged item.
	intent.OrderID, intent.Flags = selectOrder(clauses, actionClauseIdx, ownedOrders, allOrderIDs, intent.Flags)
	if intent.OrderID == "" {
		if intent.Flags["wrong_owner"] {
			intent.ReviewReason = "order referenced does not belong to sender"
		} else if intent.Flags["ambiguous_order"] {
			intent.ReviewReason = "multiple candidate orders; ambiguous reference"
		} else {
			intent.Flags["missing_order"] = true
			intent.ReviewReason = "no order reference in request"
		}
		return intent
	}

	if detected == models.ActionRefund {
		amount, ok := extractRefundAmount(clauses, actionClauseIdx)
		if ok {
			intent.AmountBDT = amount
			intent.ExplicitAmount = true
		}
	}
	return intent
}

func splitClauses(text string) []string {
	parts := clauseRe.Split(text, -1)
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if strings.TrimSpace(p) != "" {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return []string{text}
	}
	return out
}

// selectOrder resolves order references without inventing missing information.
func selectOrder(clauses []string, idx int, owned []models.Order, allKnown map[string]bool, flags map[string]bool) (string, map[string]bool) {
	ownedIDs := make(map[string]bool, len(owned))
	for _, o := range owned {
		ownedIDs[o.OrderID] = true
	}

	inAction := uniqueOrders(clauses[idx])
	candidates := filterAndClassify(inAction, ownedIDs, allKnown, flags)
	if len(candidates) == 1 {
		return candidates[0], flags
	}
	if len(candidates) > 1 {
		flags["ambiguous_order"] = true
		return "", flags
	}

	// Look back for the nearest clause with a negative descriptor and a single
	// owned order (e.g. "DP-1343 is perfect, but DP-1350 came torn. Refund the torn one.").
	for j := idx - 1; j >= 0; j-- {
		ids := uniqueOrders(clauses[j])
		classified := filterAndClassify(ids, ownedIDs, allKnown, flags)
		if len(classified) == 1 && negativeDescriptorRe.MatchString(clauses[j]) {
			return classified[0], flags
		}
		if len(classified) == 1 && !positiveDescriptorRe.MatchString(clauses[j]) {
			return classified[0], flags
		}
		if len(classified) > 1 {
			flags["ambiguous_order"] = true
			return "", flags
		}
	}
	return "", flags
}

func filterAndClassify(ids []string, owned, allKnown map[string]bool, flags map[string]bool) []string {
	var out []string
	for _, id := range ids {
		if owned[id] {
			out = append(out, id)
		} else if allKnown[id] || len(allKnown) == 0 {
			flags["wrong_owner"] = true
		}
	}
	return out
}

func uniqueOrders(s string) []string {
	matches := orderIDRe.FindAllString(s, -1)
	seen := map[string]bool{}
	out := []string{}
	for _, m := range matches {
		if !seen[m] {
			seen[m] = true
			out = append(out, m)
		}
	}
	return out
}

// extractRefundAmount finds an explicit refund amount while ignoring phone
// numbers, order IDs, and address/building numbers.
func extractRefundAmount(clauses []string, idx int) (int64, bool) {
	candidates := []string{}
	if idx >= 0 && idx < len(clauses) {
		candidates = append(candidates, clauses[idx])
	}
	// Also consider adjacent clauses that contain a refund keyword.
	for i := idx + 1; i < len(clauses) && i <= idx+1; i++ {
		if amountContextRe.MatchString(clauses[i]) {
			candidates = append(candidates, clauses[i])
		}
	}
	for _, clause := range candidates {
		cleaned := orderIDRe.ReplaceAllString(clause, " ")
		matches := numberRe.FindAllStringIndex(cleaned, -1)
		for _, loc := range matches {
			token := cleaned[loc[0]:loc[1]]
			if phoneRe.MatchString(token) {
				continue
			}
			before := cleaned[:loc[0]]
			if numPrefixRe.MatchString(before) {
				continue
			}
			var n int64
			for _, ch := range token {
				n = n*10 + int64(ch-'0')
			}
			if n > 0 && n <= 1000000 {
				return n, true
			}
		}
	}
	return 0, false
}

// IsWithdrawalText is used by the withdrawal lookahead in the service layer.
func IsWithdrawalText(text string) bool { return withdrawalRe.MatchString(text) }

// ExtractOrderIDs returns all DP-#### references in text, in order.
func ExtractOrderIDs(text string) []string { return uniqueOrders(text) }
