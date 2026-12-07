package daemon

import (
	"log/slog"
	"sync"

	"github.com/japananh/aimonitor/internal/provider"
)

// absentLogged remembers accounts already warned about a missing 5-hour
// window so a permanent condition (e.g. Ultra accounts have no 5h limit)
// logs once, not on every poll.
var absentLogged sync.Map // accountID -> struct{}

// noteAbsentFiveHour logs once per account when the weekly window is
// reported but the 5-hour one is not, and re-arms if the window returns.
func noteAbsentFiveHour(accountID int64, label string, lim provider.Limits) {
	if !lim.NoFiveHour || lim.NoSevenDay {
		absentLogged.Delete(accountID)
		return
	}
	if _, seen := absentLogged.LoadOrStore(accountID, struct{}{}); !seen {
		slog.Warn("usage reports no five_hour window; showing weekly only", "account", label)
	}
}
