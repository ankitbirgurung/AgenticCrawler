package main

import (
	"strings"
	"sync"
)

// detailStore backs short IDs emitted in budgeted output. It is process-local:
// no page or selector cache is persisted.
var detailStore = struct {
	sync.Mutex
	m map[string]string
}{m: map[string]string{}}

func rememberDetail(id, text string) {
	if strings.TrimSpace(id) == "" {
		return
	}
	detailStore.Lock()
	detailStore.m[id] = text
	detailStore.Unlock()
}

func getDetail(id string) (string, bool) {
	detailStore.Lock()
	defer detailStore.Unlock()
	s, ok := detailStore.m[strings.TrimSpace(id)]
	return s, ok
}

// clipForBudget limits output by an approximate token count (4 chars/token).
func clipForBudget(s string, tokens int) string {
	if tokens <= 0 {
		return s
	}
	limit := tokens * 4
	if limit <= 0 || len(s) <= limit {
		return s
	}
	return s[:limit] + "\n[truncated - use expand(id) or raise budget_tokens]"
}

func nextHint(s string) string {
	if strings.Contains(s, "\nnext: ") {
		return s
	}
	return strings.TrimRight(s, "\n") + "\n"
}
