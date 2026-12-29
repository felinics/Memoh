package execution

import (
	"context"

	"github.com/felinics/memoh/v2/daemon/internal/proc"
)

func validToolPeer(context.Context, proc.Identity) bool { return false }
