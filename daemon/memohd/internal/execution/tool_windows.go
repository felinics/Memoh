package execution

import (
	"context"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc"
)

func validToolPeer(context.Context, proc.Identity) bool { return false }
