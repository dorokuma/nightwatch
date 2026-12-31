package daemon

import (
	"context"

	"github.com/dorokuma/nightwatch/internal/store"
)

// EnsurePRForumTopicForTest forwards to the unexported ensurePRForumTopic for daemon_test,
// keeping the production build's public surface unchanged.
func (s *Supervisor) EnsurePRForumTopicForTest(ctx context.Context, wf store.PRWorkflow) {
	s.ensurePRForumTopic(ctx, wf)
}

// SendCurrentPRCardForTest forwards to the unexported sendCurrentPRCard for daemon_test,
// keeping the production build's public surface unchanged.
func (s *Supervisor) SendCurrentPRCardForTest(ctx context.Context, wfID string, threadID int64) {
	s.sendCurrentPRCard(ctx, wfID, threadID)
}
