//go:build !windows

package backup

import "context"

func PatrisState(context.Context) ProcessState { return Unknown }
