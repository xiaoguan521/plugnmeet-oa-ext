package handler

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"plugnmeet-oa-ext/internal/pnm"
)

const (
	pastStatsMaxPages         = 50
	pastStatsPageLimit uint32 = 100
	pastStatsDayBuckets       = 30
	pastStatsWeekBuckets      = 12
	pastStatsMonthBuckets     = 12
)

var cstLocation = time.FixedZone("CST", 8*3600)

type pastStatsCacheEntry struct {
	expiresAt time.Time
	payload   *adminPastStatsResponse
}

type adminPastStatsPeriod struct {
	MeetingCount      int64 `json:"meeting_count"`
	ParticipantVisits int64 `json:"participant_visits"`
	UniqueUsers       int64 `json:"unique_users"`
	MaxPeak           int64 `json:"max_peak"`
	TotalDurationSec  int64 `json:"total_duration_sec"`
}

type adminPastStatsBucket struct {
	Key               string `json:"key"`
	Label             string `json:"label"`
	RangeLabel        string `json:"range_label"`
	MeetingCount      int64  `json:"meeting_count"`
	ParticipantVisits int64  `json:"participant_visits"`
	UniqueUsers       int64  `json:"unique_users"`
	MaxPeak           int64  `json:"max_peak"`
	TotalDurationSec  int64  `json:"total_duration_sec"`
}

type adminPastStatsSummary struct {
	Today  adminPastStatsPeriod `json:"today"`
	Week   adminPastStatsPeriod `json:"week"`
	Month  adminPastStatsPeriod `json:"month"`
	Window adminPastStatsPeriod `json:"window"`
}

type adminPastStatsResponse struct {
	Granularity  string                 `json:"granularity"`
	ExcludeOps   bool                   `json:"exclude_ops"`
	Summary      adminPastStatsSummary  `json:"summary"`
	Buckets      []adminPastStatsBucket `json:"buckets"`
	ScannedRooms int                    `json:"scanned_rooms"`
	Truncated    bool                   `json:"truncated"`
	GeneratedAt  int64                  `json:"generated_at"`
}

type statsAccumulator struct {
	meetingCount      int64
	participantVisits int64
	maxPeak           int64
	totalDurationSec  int64
	uniqueUsers       map[string]struct{}
}

func newStatsAccumulator() *statsAccumulator {
	return &statsAccumulator{
		uniqueUsers: make(map[string]struct{}),
	}
}

func (a *statsAccumulator) add(visits, peak, durationSec int64, userKeys []string) {
	a.meetingCount++
	a.participantVisits += visits
	if peak > a.maxPeak {
		a.maxPeak = peak
	}
	if durationSec > 0 {
		a.totalDurationSec += durationSec
	}
	for _, k := range userKeys {
		if k != "" {
			a.uniqueUsers[k] = struct{}{}
		}
	}
}

func (a *statsAccumulator) toPeriod() adminPastStatsPeriod {
	return adminPastStatsPeriod{
		MeetingCount:      a.meetingCount,
		ParticipantVisits: a.participantVisits,
		UniqueUsers:       int64(len(a.uniqueUsers)),
		MaxPeak:           a.maxPeak,
		TotalDurationSec:  a.totalDurationSec,
	}
}

func normalizeStatsGranularity(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "week":
		return "week"
	case "month":
		return "month"
	default:
		return "day"
	}
}

func isOpsTestRoom(roomID string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(roomID)), "ops-")
}

func parseRoomTimestamp(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			if t.IsZero() || t.Year() < 2000 {
				return time.Time{}, false
			}
			return t.In(cstLocation), true
		}
	}
	if t, err := time.ParseInLocation("2006-01-02 15:04:05", s, cstLocation); err == nil {
		if t.IsZero() || t.Year() < 2000 {
			return time.Time{}, false
		}
		return t, true
	}
	return time.Time{}, false
}

func startOfDayCST(t time.Time) time.Time {
	tt := t.In(cstLocation)
	return time.Date(tt.Year(), tt.Month(), tt.Day(), 0, 0, 0, 0, cstLocation)
}

func startOfWeekMondayCST(t time.Time) time.Time {
	day := startOfDayCST(t)
	wd := int(day.Weekday())
	// Sunday = 0 -> offset 6; Monday = 1 -> offset 0; ... Saturday = 6 -> offset 5.
	offset := (wd + 6) % 7
	return day.AddDate(0, 0, -offset)
}

func startOfMonthCST(t time.Time) time.Time {
	tt := t.In(cstLocation)
	return time.Date(tt.Year(), tt.Month(), 1, 0, 0, 0, 0, cstLocation)
}

type bucketTemplate struct {
	key        string
	label      string
	rangeLabel string
	acc        *statsAccumulator
}

func buildStatBuckets(nowCST time.Time, granularity string) (time.Time, []*bucketTemplate, map[string]*bucketTemplate) {
	todayStart := startOfDayCST(nowCST)
	weekStart := startOfWeekMondayCST(nowCST)
	monthStart := startOfMonthCST(nowCST)

	var templates []*bucketTemplate
	byKey := make(map[string]*bucketTemplate)
	var windowStart time.Time

	switch granularity {
	case "week":
		windowStart = weekStart.AddDate(0, 0, -7*(pastStatsWeekBuckets-1))
		templates = make([]*bucketTemplate, 0, pastStatsWeekBuckets)
		for i := 0; i < pastStatsWeekBuckets; i++ {
			ws := windowStart.AddDate(0, 0, 7*i)
			we := ws.AddDate(0, 0, 6)
			key := ws.Format("2006-01-02")
			tpl := &bucketTemplate{
				key:        key,
				label:      ws.Format("01/02"),
				rangeLabel: fmt.Sprintf("%s ~ %s", ws.Format("2006-01-02"), we.Format("01-02")),
				acc:        newStatsAccumulator(),
			}
			templates = append(templates, tpl)
			byKey[key] = tpl
		}
	case "month":
		windowStart = monthStart.AddDate(0, -(pastStatsMonthBuckets - 1), 0)
		templates = make([]*bucketTemplate, 0, pastStatsMonthBuckets)
		for i := 0; i < pastStatsMonthBuckets; i++ {
			ms := windowStart.AddDate(0, i, 0)
			key := ms.Format("2006-01")
			tpl := &bucketTemplate{
				key:        key,
				label:      ms.Format("06/01"),
				rangeLabel: ms.Format("2006年01月"),
				acc:        newStatsAccumulator(),
			}
			templates = append(templates, tpl)
			byKey[key] = tpl
		}
	default: // "day"
		windowStart = todayStart.AddDate(0, 0, -(pastStatsDayBuckets - 1))
		templates = make([]*bucketTemplate, 0, pastStatsDayBuckets)
		for i := 0; i < pastStatsDayBuckets; i++ {
			ds := windowStart.AddDate(0, 0, i)
			key := ds.Format("2006-01-02")
			tpl := &bucketTemplate{
				key:        key,
				label:      ds.Format("01-02"),
				rangeLabel: key,
				acc:        newStatsAccumulator(),
			}
			templates = append(templates, tpl)
			byKey[key] = tpl
		}
	}

	return windowStart, templates, byKey
}

func bucketKeyForTime(t time.Time, granularity string) string {
	switch granularity {
	case "week":
		return startOfWeekMondayCST(t).Format("2006-01-02")
	case "month":
		return startOfMonthCST(t).Format("2006-01")
	default:
		return startOfDayCST(t).Format("2006-01-02")
	}
}

func extractDistinctUserKeys(participants []adminParticipantItem) []string {
	if len(participants) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(participants))
	keys := make([]string, 0, len(participants))
	for _, p := range participants {
		k := strings.TrimSpace(p.ExUserID)
		if k == "" {
			k = strings.TrimSpace(p.Identity)
		}
		if k == "" {
			continue
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		keys = append(keys, k)
	}
	return keys
}

func (h *AdminHandler) handlePastRoomsStats(w http.ResponseWriter, r *http.Request, _ string) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"status": false, "msg": "method not allowed"})
		return
	}

	q := r.URL.Query()
	granularity := normalizeStatsGranularity(q.Get("granularity"))
	excludeOps := q.Get("exclude_ops") == "1" || strings.EqualFold(q.Get("exclude_ops"), "true")
	forceRefresh := q.Get("refresh") == "1"

	cacheKey := fmt.Sprintf("%s:%v", granularity, excludeOps)
	now := h.now()
	if !forceRefresh {
		h.pastStatsMu.Lock()
		cached, ok := h.pastStatsCache[cacheKey]
		h.pastStatsMu.Unlock()
		if ok && cached != nil && now.Before(cached.expiresAt) {
			writeJSON(w, http.StatusOK, map[string]any{
				"status": true,
				"msg":    "success",
				"data":   cached.payload,
			})
			return
		}
	}

	resp, err := h.computePastRoomsStats(r.Context(), now, granularity, excludeOps)
	if err != nil {
		log.Printf("[admin] computePastRoomsStats failed: %v", err)
		writeJSON(w, http.StatusBadGateway, map[string]any{"status": false, "msg": "统计历史会议失败: " + err.Error()})
		return
	}

	h.pastStatsMu.Lock()
	h.pastStatsCache[cacheKey] = &pastStatsCacheEntry{
		expiresAt: now.Add(adminPastStatsCacheTTL),
		payload:   resp,
	}
	h.pastStatsMu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"status": true,
		"msg":    "success",
		"data":   resp,
	})
}

type statRoomCandidate struct {
	info        pnm.PastRoomInfo
	createdCST  time.Time
	durationSec int64
	analytics   *pastRoomAnalytics
}

func (h *AdminHandler) computePastRoomsStats(ctx context.Context, now time.Time, granularity string, excludeOps bool) (*adminPastStatsResponse, error) {
	nowCST := now.In(cstLocation)
	todayStart := startOfDayCST(nowCST)
	weekStart := startOfWeekMondayCST(nowCST)
	monthStart := startOfMonthCST(nowCST)

	windowStart, templates, byKey := buildStatBuckets(nowCST, granularity)

	// Ensure we scan back far enough to cover Today, Week, Month AND the requested window.
	cutoff := windowStart
	if monthStart.Before(cutoff) {
		cutoff = monthStart
	}
	if weekStart.Before(cutoff) {
		cutoff = weekStart
	}

	var candidates []statRoomCandidate
	seenSID := make(map[string]struct{})
	scanned := 0
	truncated := false

	for page := 0; page < pastStatsMaxPages; page++ {
		from := uint32(page) * pastStatsPageLimit
		res, err := h.pnm.FetchPastRooms(ctx, pnm.FetchPastRoomsReq{
			From:    from,
			Limit:   pastStatsPageLimit,
			OrderBy: "DESC",
		})
		if err != nil {
			// If first page fails, return error; if a later page fails, surface it too.
			return nil, err
		}
		if res == nil || len(res.RoomsList) == 0 {
			break
		}

		reachedCutoff := false
		for _, pr := range res.RoomsList {
			scanned++
			if isZeroOrInvalidEndedTime(pr.Ended) {
				continue
			}
			createdCST, ok := parseRoomTimestamp(pr.Created)
			if !ok {
				continue
			}
			if createdCST.Before(cutoff) {
				reachedCutoff = true
				break
			}
			if excludeOps && isOpsTestRoom(pr.RoomID) {
				continue
			}
			dedupKey := pr.RoomSID
			if dedupKey == "" {
				dedupKey = pr.RoomID + "@" + pr.Created
			}
			if _, dup := seenSID[dedupKey]; dup {
				continue
			}
			seenSID[dedupKey] = struct{}{}

			var dur int64
			if endedCST, okEnd := parseRoomTimestamp(pr.Ended); okEnd && endedCST.After(createdCST) {
				dur = int64(endedCST.Sub(createdCST).Seconds())
			}
			candidates = append(candidates, statRoomCandidate{
				info:        pr,
				createdCST:  createdCST,
				durationSec: dur,
			})
		}

		if reachedCutoff {
			break
		}
		nextFrom := uint64(from) + uint64(len(res.RoomsList))
		if uint64(len(res.RoomsList)) < uint64(pastStatsPageLimit) || (res.TotalRooms > 0 && nextFrom >= uint64(res.TotalRooms)) {
			break
		}
		if page == pastStatsMaxPages-1 {
			truncated = true
		}
	}

	// Concurrently hydrate analytics (hits memory/Redis cache first).
	var wg sync.WaitGroup
	sem := make(chan struct{}, 6)
	for i := range candidates {
		aid := strings.TrimSpace(candidates[i].info.AnalyticsFileID)
		if aid == "" {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int, artifactID string) {
			defer wg.Done()
			defer func() { <-sem }()
			stats, err := h.fetchPastRoomAnalytics(ctx, artifactID)
			if err != nil {
				log.Printf("[admin-stats] load analytics room_id=%s artifact_id=%s failed: %v", candidates[idx].info.RoomID, artifactID, err)
				return
			}
			candidates[idx].analytics = stats
		}(i, aid)
	}
	wg.Wait()

	todayAcc := newStatsAccumulator()
	weekAcc := newStatsAccumulator()
	monthAcc := newStatsAccumulator()
	windowAcc := newStatsAccumulator()

	for _, c := range candidates {
		var visits, peak int64
		var userKeys []string
		if c.analytics != nil {
			visits = c.analytics.TotalParticipants
			peak = c.analytics.PeakParticipants
			if visits == 0 && peak > 0 {
				visits = peak
			}
			userKeys = extractDistinctUserKeys(c.analytics.Participants)
		} else if int64(c.info.JoinedParticipants) > 0 {
			visits = int64(c.info.JoinedParticipants)
			peak = visits
		}

		if !c.createdCST.Before(todayStart) {
			todayAcc.add(visits, peak, c.durationSec, userKeys)
		}
		if !c.createdCST.Before(weekStart) {
			weekAcc.add(visits, peak, c.durationSec, userKeys)
		}
		if !c.createdCST.Before(monthStart) {
			monthAcc.add(visits, peak, c.durationSec, userKeys)
		}
		if !c.createdCST.Before(windowStart) {
			windowAcc.add(visits, peak, c.durationSec, userKeys)
			key := bucketKeyForTime(c.createdCST, granularity)
			if tpl, ok := byKey[key]; ok {
				tpl.acc.add(visits, peak, c.durationSec, userKeys)
			}
		}
	}

	buckets := make([]adminPastStatsBucket, 0, len(templates))
	for _, tpl := range templates {
		p := tpl.acc.toPeriod()
		buckets = append(buckets, adminPastStatsBucket{
			Key:               tpl.key,
			Label:             tpl.label,
			RangeLabel:        tpl.rangeLabel,
			MeetingCount:      p.MeetingCount,
			ParticipantVisits: p.ParticipantVisits,
			UniqueUsers:       p.UniqueUsers,
			MaxPeak:           p.MaxPeak,
			TotalDurationSec:  p.TotalDurationSec,
		})
	}

	return &adminPastStatsResponse{
		Granularity: granularity,
		ExcludeOps:  excludeOps,
		Summary: adminPastStatsSummary{
			Today:  todayAcc.toPeriod(),
			Week:   weekAcc.toPeriod(),
			Month:  monthAcc.toPeriod(),
			Window: windowAcc.toPeriod(),
		},
		Buckets:      buckets,
		ScannedRooms: scanned,
		Truncated:    truncated,
		GeneratedAt:  now.UTC().Unix(),
	}, nil
}
