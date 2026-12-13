package backup

import (
	"context"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/processmon"
)

func PatrisState(ctx context.Context) ProcessState {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	running, err := processmon.IsProcessRunningContext(ctx, "patris81.exe")
	if err != nil || ctx.Err() != nil {
		return Unknown
	}
	if running {
		return Running
	}
	return Closed
}
