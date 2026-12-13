package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"time"
	_ "time/tzdata"

	"github.com/atomicdeploy/patris-export/pkg/backup"
	"github.com/spf13/cobra"
)

func newBackupCommand() *cobra.Command {
	var repository string
	root := &cobra.Command{Use: "backup", Short: "Capture and restore Patris filesystem revisions", SilenceUsage: true}
	root.PersistentFlags().StringVar(&repository, "repository", "", "Dedicated local backup repository")
	_ = root.MarkPersistentFlagRequired("repository")
	open := func() (*backup.Store, error) { return backup.Open(repository) }
	for _, command := range []string{"capture", "tick", "watch"} {
		root.AddCommand(newBackupCaptureCommand(command, open))
	}
	list := &cobra.Command{Use: "list SCOPE", Short: "List revision IDs for project or backup_p", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := open()
			if err != nil {
				return err
			}
			ids, err := store.List(args[0])
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(ids)
		}}
	inspect := &cobra.Command{Use: "inspect SCOPE REVISION", Short: "Show inventory, changes and capture metadata", Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := open()
			if err != nil {
				return err
			}
			revision, err := store.Read(args[0], args[1])
			if err != nil {
				return err
			}
			out := json.NewEncoder(cmd.OutOrStdout())
			out.SetIndent("", "  ")
			return out.Encode(revision)
		}}
	remoteList := &cobra.Command{Use: "remote-list SCOPE", Short: "Discover revisions in a second repository", Args: cobra.ExactArgs(1)}
	var listEndpoint backup.Endpoint
	backupEndpointFlags(remoteList, &listEndpoint)
	remoteList.RunE = func(cmd *cobra.Command, args []string) error {
		store, err := open()
		if err != nil {
			return err
		}
		ids, err := store.RemoteList(cmd.Context(), args[0], listEndpoint)
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(ids)
	}
	root.AddCommand(list, inspect, remoteList)
	for _, kind := range []string{"archive", "restore", "send", "fetch"} {
		command := &cobra.Command{Args: cobra.ExactArgs(2)}
		var target string
		var endpoint backup.Endpoint
		switch kind {
		case "archive":
			command.Use = "archive SCOPE REVISION"
			command.Short = "Assemble one verified tar.gz archive"
			command.Flags().StringVar(&target, "to", "", "New archive filename")
			_ = command.MarkFlagRequired("to")
		case "restore":
			command.Use = "restore SCOPE REVISION"
			command.Short = "Reconstruct a revision in a new directory"
			command.Flags().StringVar(&target, "to", "", "New destination directory")
			_ = command.MarkFlagRequired("to")
		case "send":
			command.Use = "send SCOPE REVISION"
			command.Short = "Send and verify a revision and its required history"
			backupEndpointFlags(command, &endpoint)
		case "fetch":
			command.Use = "fetch SCOPE REVISION"
			command.Short = "Recover a revision and its required history"
			backupEndpointFlags(command, &endpoint)
		}
		command.RunE = func(cmd *cobra.Command, args []string) error {
			store, err := open()
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt)
			defer stop()
			progress := backupReporter(cmd.ErrOrStderr())
			switch kind {
			case "archive":
				return store.Archive(ctx, args[0], args[1], target, progress)
			case "restore":
				return store.Restore(ctx, args[0], args[1], target, progress)
			case "send":
				return store.Send(ctx, args[0], args[1], endpoint, progress)
			case "fetch":
				return store.Fetch(ctx, args[0], args[1], endpoint, progress)
			}
			return fmt.Errorf("unknown backup command")
		}
		root.AddCommand(command)
	}
	return root
}

func backupEndpointFlags(command *cobra.Command, endpoint *backup.Endpoint) {
	command.Flags().StringVar(&endpoint.Directory, "directory", "", "Second repository directory or mounted SMB share")
	command.Flags().StringVar(&endpoint.Remote, "remote", "", "Named rclone remote and dedicated subdirectory")
	command.Flags().StringVar(&endpoint.Binary, "rclone", "", "Path to rclone executable (default: PATH)")
	command.MarkFlagsMutuallyExclusive("directory", "remote")
}

func backupReporter(w io.Writer) backup.Reporter {
	encoder := json.NewEncoder(w)
	var last time.Time
	var phase string
	return func(event backup.Progress) {
		now := time.Now()
		terminal := event.Phase == "captured" || event.Phase == "unchanged" || event.Phase == "restored" ||
			(event.TotalItems > 0 && event.Items == event.TotalItems) ||
			(event.Phase == "assemble" && event.Bytes == event.TotalBytes)
		if !terminal && phase == event.Phase && now.Sub(last) < time.Second && event.Phase != "upload" && event.Phase != "download" {
			return
		}
		phase, last = event.Phase, now
		_ = encoder.Encode(event)
	}
}

func newBackupCaptureCommand(kind string, open func() (*backup.Store, error)) *cobra.Command {
	shorts := map[string]string{
		"capture": "Capture after a manual or external event",
		"tick":    "Run a due daily backup and monthly or weekly full checkpoint",
		"watch":   "Check the schedule and optionally detect when Patris closes",
	}
	cmd := &cobra.Command{Use: kind, Short: shorts[kind], Args: cobra.NoArgs}
	var opts backup.CaptureOptions
	var endpoint backup.Endpoint
	var policy backupCalendar
	var afterClose bool
	var interval time.Duration
	cmd.Flags().StringVar(&opts.ProjectRoot, "project", "", "Patris project directory")
	cmd.Flags().StringVar(&opts.BackupPRoot, "backup-p", "", "Separate backup_p directory; includes its entire contents")
	cmd.Flags().BoolVar(&opts.Selection.All, "all-accounts", false, "Include every project dataN account")
	cmd.Flags().StringSliceVar(&opts.Selection.Accounts, "account", nil, "Include only these dataN account directories")
	cmd.MarkFlagsMutuallyExclusive("all-accounts", "account")
	cmd.Flags().BoolVar(&opts.AllowUnconfirmed, "allow-unconfirmed", false, "Permit a best-effort filesystem capture with Patris running or its state unknown")
	backupEndpointFlags(cmd, &endpoint)
	if kind == "capture" {
		cmd.Flags().BoolVar(&opts.Full, "full", false, "Request a standalone full archive")
		cmd.Flags().StringVar(&opts.Trigger, "trigger", "manual", "Trigger label: manual, external, patris_closed, or shutdown")
	} else {
		cmd.Flags().StringVar(&policy.zone, "timezone", "Local", "IANA timezone for the schedule")
		cmd.Flags().StringVar(&policy.window, "window", "", "Daily local time window HH:MM-HH:MM")
		cmd.Flags().StringSliceVar(&policy.days, "days", nil, "Eligible days, e.g. sat,sun,mon,tue,wed,thu")
		cmd.Flags().BoolVar(&policy.weekly, "weekly-full", false, "Also take a full checkpoint at the first eligible time of each ISO week")
	}
	if kind == "watch" {
		cmd.Flags().BoolVar(&afterClose, "after-close", false, "Also capture on a detected running-to-closed transition")
		cmd.Flags().DurationVar(&interval, "interval", time.Minute, "Polling interval")
	}
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		store, err := open()
		if err != nil {
			return err
		}
		if opts.ProjectRoot == "" && opts.BackupPRoot == "" {
			return fmt.Errorf("configure --project, --backup-p, or both")
		}
		if err := backup.ValidateDestination(endpoint, opts.ProjectRoot, opts.BackupPRoot); err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt)
		defer stop()
		opts.Progress = backupReporter(cmd.ErrOrStderr())
		output := json.NewEncoder(cmd.OutOrStdout())
		run := func(options backup.CaptureOptions) error {
			results, captureErr := store.Capture(ctx, options)
			var errs []error
			errs = append(errs, captureErr)
			for _, result := range results {
				errs = append(errs, output.Encode(result))
				if endpoint.Directory != "" || endpoint.Remote != "" {
					errs = append(errs, store.SendOnce(ctx, result.Scope, result.Revision, endpoint, opts.Progress))
				}
			}
			return errors.Join(errs...)
		}
		if kind == "capture" {
			return run(opts)
		}
		calendar, err := policy.parse()
		if err != nil {
			return err
		}
		tick := func() error {
			slot, allowed := calendar.slot(time.Now())
			if !allowed {
				return nil
			}
			scheduled := opts
			scheduled.Schedule, scheduled.Trigger = &slot, "scheduled"
			return run(scheduled)
		}
		if kind == "tick" {
			return tick()
		}
		if interval <= 0 {
			return fmt.Errorf("polling interval must be positive")
		}
		timer := time.NewTicker(interval)
		defer timer.Stop()
		lastKnown := backup.Unknown
		closePending := false
		encoder := json.NewEncoder(cmd.ErrOrStderr())
		var lastError string
		for {
			var runErr error
			if afterClose {
				current := backup.PatrisState(ctx)
				if current == backup.Closed && lastKnown == backup.Running {
					closePending = true
				}
				if current == backup.Running {
					closePending = false
				}
				if current != backup.Unknown {
					lastKnown = current
				}
				if closePending && current == backup.Closed {
					closed := opts
					closed.Trigger = "patris_closed"
					runErr = run(closed)
					closePending = runErr != nil
				}
			}
			runErr = errors.Join(runErr, tick())
			if runErr == nil {
				lastError = ""
			} else if runErr.Error() != lastError {
				lastError = runErr.Error()
				_ = encoder.Encode(map[string]string{"phase": "watch_error", "error": lastError})
			}
			select {
			case <-ctx.Done():
				return nil
			case <-timer.C:
			}
		}
	}
	return cmd
}

type backupCalendar struct {
	zone, window string
	days         []string
	weekly       bool
}

type parsedBackupCalendar struct {
	location   *time.Location
	start, end int
	restricted bool
	weekdays   map[time.Weekday]bool
	weekly     bool
}

func (policy backupCalendar) parse() (parsedBackupCalendar, error) {
	loc, err := time.LoadLocation(policy.zone)
	if err != nil {
		return parsedBackupCalendar{}, err
	}
	parsed := parsedBackupCalendar{location: loc, weekly: policy.weekly, weekdays: map[time.Weekday]bool{}}
	if policy.window != "" {
		start, end, ok := strings.Cut(policy.window, "-")
		a, errA := time.Parse("15:04", start)
		b, errB := time.Parse("15:04", end)
		if !ok || len(start) != 5 || len(end) != 5 || start == end || errA != nil || errB != nil {
			return parsed, fmt.Errorf("window must be HH:MM-HH:MM with different start and end")
		}
		parsed.start, parsed.end, parsed.restricted = a.Hour()*60+a.Minute(), b.Hour()*60+b.Minute(), true
	}
	for _, day := range policy.days {
		matched := false
		for weekday := time.Sunday; weekday <= time.Saturday; weekday++ {
			if strings.EqualFold(day, weekday.String()[:3]) {
				parsed.weekdays[weekday] = true
				matched = true
				break
			}
		}
		if !matched {
			return parsed, fmt.Errorf("invalid schedule day %q", day)
		}
	}
	return parsed, nil
}

func (p parsedBackupCalendar) slot(now time.Time) (backup.ScheduleSlot, bool) {
	local := now.In(p.location)
	minute := local.Hour()*60 + local.Minute()
	if p.restricted {
		switch {
		case p.start < p.end && (minute < p.start || minute >= p.end):
			return backup.ScheduleSlot{}, false
		case p.start > p.end && minute >= p.end && minute < p.start:
			return backup.ScheduleSlot{}, false
		case p.start > p.end && minute < p.end:
			local = local.AddDate(0, 0, -1)
		}
	}
	if len(p.weekdays) > 0 && !p.weekdays[local.Weekday()] {
		return backup.ScheduleSlot{}, false
	}
	return backup.NewScheduleSlot(local, p.weekly), true
}
