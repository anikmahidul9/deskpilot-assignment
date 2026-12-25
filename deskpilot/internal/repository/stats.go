package repository

import (
	"context"
	"fmt"
)

// Stats is the response of GET /ai/stats. Every metric's denominator is
// included in Definitions so the response is self-documenting.
type Stats struct {
	TotalMessages                int               `json:"total_messages"`
	ProcessedMessages            int               `json:"processed_messages"`
	AcceptedSuggestions          int               `json:"accepted_suggestions"`
	AcceptedActions              int               `json:"accepted_actions"`
	BlockedSuggestions           int               `json:"blocked_suggestions"`
	SentForHumanReview           int               `json:"messages_sent_for_human_review"`
	AIFailureRate                float64           `json:"ai_failure_rate"`
	AverageAIResponseTimeMS      float64           `json:"average_ai_response_time_ms"`
	TotalTokenUsage              int64             `json:"total_token_usage"`
	AIOverrideRate               float64           `json:"ai_override_rate"`
	UnresolvedAmbiguousActions   int               `json:"unresolved_ambiguous_actions"`
	DeterministicFallbackActions int               `json:"deterministic_fallback_actions"`
	Definitions                  map[string]string `json:"definitions"`
}

// ComputeStats derives operational metrics directly from persisted audit data.
func (s *Store) ComputeStats(ctx context.Context) (Stats, error) {
	var st Stats
	err := s.pool.QueryRow(ctx, `
		SELECT
			count(*),
			count(*) FILTER (WHERE status = 'terminal')
		FROM messages`).Scan(&st.TotalMessages, &st.ProcessedMessages)
	if err != nil {
		return Stats{}, fmt.Errorf("stats messages: %w", err)
	}

	var aiFailures, totalLatencyMS, totalAttempts int64
	err = s.pool.QueryRow(ctx, `
		SELECT
			count(*) FILTER (WHERE validation_status = 'valid' AND outcome = action),
			count(*) FILTER (WHERE validation_status = 'valid' AND (outcome IS NULL OR outcome <> action)),
			count(*) FILTER (WHERE validation_status <> 'valid'),
			COALESCE(sum(latency_ms), 0),
			COALESCE(sum(attempts), 0),
			COALESCE(sum(tokens), 0)
		FROM ai_suggestions a
		JOIN messages m ON m.id = a.message_id`).Scan(
		&st.AcceptedSuggestions, &st.BlockedSuggestions, &aiFailures,
		&totalLatencyMS, &totalAttempts, &st.TotalTokenUsage)
	if err != nil {
		return Stats{}, fmt.Errorf("stats ai: %w", err)
	}
	if totalAttempts > 0 {
		st.AIFailureRate = float64(aiFailures) / float64(totalAttempts)
		st.AverageAIResponseTimeMS = float64(totalLatencyMS) / float64(totalAttempts)
	}

	err = s.pool.QueryRow(ctx, `
		SELECT
			count(*) FILTER (WHERE state = 'succeeded'),
			count(*) FILTER (WHERE state IN ('unknown', 'needs_review'))
		FROM actions`).Scan(&st.AcceptedActions, &st.UnresolvedAmbiguousActions)
	if err != nil {
		return Stats{}, fmt.Errorf("stats actions: %w", err)
	}

	err = s.pool.QueryRow(ctx, `
		SELECT count(*) FROM messages WHERE outcome = 'human' OR status = 'awaiting_approval'`).Scan(&st.SentForHumanReview)
	if err != nil {
		return Stats{}, fmt.Errorf("stats human review: %w", err)
	}
	err = s.pool.QueryRow(ctx, `
		SELECT count(*) FROM messages
		WHERE outcome IN ('refund','cancel_order','change_address')
		  AND intent_flags ? 'ai_failed'`).Scan(&st.DeterministicFallbackActions)
	if err != nil {
		return Stats{}, fmt.Errorf("stats fallback: %w", err)
	}

	// Custom degradation metric: valid AI suggestions whose action or refund
	// amount was NOT what was finally executed (or that were actionable but
	// produced no shop action at all).
	var validSuggestions, overridden int
	err = s.pool.QueryRow(ctx, `
		SELECT
			count(*),
			count(*) FILTER (
				WHERE COALESCE(a.action, '') NOT IN ('reply', 'refund', 'cancel_order', 'change_address')
				   OR a.action <> COALESCE(act.action, 'reply')
				   OR (a.action = 'refund' AND (act.amount_bdt IS NULL OR act.amount_bdt <> a.amount_bdt))
				   OR (a.action IN ('cancel_order', 'change_address') AND act.id IS NULL)
			)
		FROM ai_suggestions a
		JOIN messages m ON m.id = a.message_id
		LEFT JOIN actions act ON act.message_id = a.message_id
		WHERE a.validation_status = 'valid'`).Scan(&validSuggestions, &overridden)
	if err != nil {
		return Stats{}, fmt.Errorf("stats overrides: %w", err)
	}
	if validSuggestions > 0 {
		st.AIOverrideRate = float64(overridden) / float64(validSuggestions)
	}

	st.Definitions = map[string]string{
		"accepted_suggestions":           "valid AI suggestions whose action equals the final message outcome; denominator = messages with a valid AI suggestion",
		"accepted_actions":               "shop action intents in state succeeded; denominator = all persisted shop action intents",
		"blocked_suggestions":            "valid AI suggestions whose message outcome was not the suggested action; denominator = messages with a valid AI suggestion",
		"messages_sent_for_human_review": "messages with outcome human or status awaiting_approval; denominator = all submitted messages",
		"ai_failure_rate":                "messages whose final AI suggestion had validation_status != valid (timeout, 429/503 exhaustion, malformed/invalid response); denominator = messages with an AI suggestion record",
		"average_ai_response_time_ms":    "sum of latency across all AI HTTP attempts divided by total AI HTTP attempts; denominator = total AI HTTP attempts",
		"total_token_usage":              "sum of tokens reported in successfully validated AI responses",
		"ai_override_rate":               "CUSTOM DEGRADATION METRIC: valid AI suggestions where the executed action/amount differed from the suggestion or no shop action was executed; denominator = messages with a valid AI suggestion",
		"unresolved_ambiguous_actions":   "CUSTOM DEGRADATION METRIC: action intents left in unknown or needs_review after ambiguous shop timeouts; denominator = all persisted shop action intents",
		"deterministic_fallback_actions": "CUSTOM DEGRADATION METRIC: actions executed by the independent deterministic policy engine after the AI response failed validation; denominator = all executed shop actions",
	}
	return st, nil
}
