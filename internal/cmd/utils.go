package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/hop-/goi/internal/broker"
	"github.com/hop-/goi/internal/config"
	"github.com/hop-/goi/internal/store/sqlite"
	"github.com/spf13/cobra"
)

const utilsLong = `Offline tools for a stopped server's data directory (ROOT_DIR, -R).

They open goi.db directly and take the data-directory lock, so they fail
with "data directory is in use by another goi process" while a server runs
on it; then inspect the running server with "goi client" instead. They
never create a database: a directory without goi.db is an error.`

func newUtilsCmd(cfg *config.Config) *cobra.Command {
	c := &cobra.Command{
		Use:   "utils",
		Short: "Inspect or check a data directory offline (server stopped)",
		Long:  utilsLong,
		Example: `  goi utils stats
  goi utils stats -R /var/lib/goi --format json
  goi utils verify -R /var/lib/goi`,
		Args: cobra.NoArgs,
		RunE: showHelp,
	}
	config.RegisterFlagsFor(c.PersistentFlags(), cfg, "ROOT_DIR")
	c.AddCommand(newUtilsStatsCmd(cfg), newUtilsVerifyCmd(cfg))
	return c
}

func newUtilsStatsCmd(cfg *config.Config) *cobra.Command {
	var format string
	c := &cobra.Command{
		Use:   "stats",
		Short: "Show topic and group counts and sizes from goi.db",
		Long: `Show every topic's settings, offsets, message count and bytes, and each
group's cursor, ack floor, pending, expired and lag, read from goi.db in
the data directory, with the database file size. It is the offline twin
of "goi client topics stats" and "goi client groups stats"; while a server
holds the data directory, use those instead.`,
		Example: `  goi utils stats
  goi utils stats -R /var/lib/goi
  goi utils stats --format json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := checkFormat(format); err != nil {
				return err
			}
			cmd.SilenceUsage = true
			return utilsStats(cmd.Context(), cmd.OutOrStdout(), cmd.ErrOrStderr(), cfg.RootDir, format)
		},
	}
	addFormatFlag(c, &format)
	return c
}

func newUtilsVerifyCmd(cfg *config.Config) *cobra.Command {
	var format string
	c := &cobra.Command{
		Use:   "verify",
		Short: "Check goi.db for damage and broken invariants; exit 1 on problems",
		Long: `Check the data directory's goi.db offline: its format and version (a
file that is not goi's, written by a newer goi, or too old to upgrade is a
problem), SQLite's integrity_check, the foreign keys, and the offset
invariants (every group's next offset is at most its topic's, and every
pending offset is below its group's next offset).

It prints one line per problem and a summary line, or the report as JSON
with --format json, and exits 1 when it found a problem, 0 otherwise. It
never changes the file: a database of the previous storage format, which
the server would upgrade, is reported as needing an upgrade (exit 1).`,
		Example: `  goi utils verify
  goi utils verify -R /var/lib/goi --format json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := checkFormat(format); err != nil {
				return err
			}
			cmd.SilenceUsage = true
			return utilsVerify(cmd.Context(), cmd.OutOrStdout(), cmd.ErrOrStderr(), cfg.RootDir, format)
		},
	}
	addFormatFlag(c, &format)
	return c
}

// openOffline opens the store in dir for a utils command: never creating
// it, with notices on stderr, and with the lock hint on ErrDataDirInUse.
// With noUpgrade, a previous-format file fails with sqlite.ErrNeedsUpgrade
// and the format check only reads it.
func openOffline(ctx context.Context, stderr io.Writer, dir string, noUpgrade bool) (*sqlite.Store, error) {
	log := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	s, err := sqlite.Open(ctx, dir, sqlite.Options{Logger: log, NoCreate: true, NoUpgrade: noUpgrade})
	if errors.Is(err, sqlite.ErrDataDirInUse) {
		return nil, fmt.Errorf(`%w (hint: a goi server is running on this data directory; inspect it with "goi client topics stats TOPIC", see "goi client --help")`, err)
	}
	return s, err
}

// closeOffline closes s, adding its error to err.
func closeOffline(s *sqlite.Store, err *error) {
	if cerr := s.Close(); cerr != nil {
		*err = errors.Join(*err, cerr)
	}
}

type utilsGroupJSON struct {
	Name       string `json:"name"`
	CreatedAt  string `json:"created_at"`
	NextOffset int64  `json:"next_offset"`
	AckFloor   int64  `json:"ack_floor"`
	Pending    int64  `json:"pending"`
	Expired    int64  `json:"expired"`
	Lag        int64  `json:"lag"`
}

type utilsTopicJSON struct {
	Name        string           `json:"name"`
	CreatedAt   string           `json:"created_at"`
	Settings    settingsJSON     `json:"settings"`
	FirstOffset int64            `json:"first_offset"`
	NextOffset  int64            `json:"next_offset"`
	Count       int64            `json:"count"`
	Bytes       int64            `json:"bytes"`
	Groups      []utilsGroupJSON `json:"groups"`
}

type utilsStatsJSON struct {
	Path          string           `json:"path"`
	FormatVersion int              `json:"format_version"`
	FileBytes     int64            `json:"file_bytes"`
	Topics        []utilsTopicJSON `json:"topics"`
}

// utilsStats prints the figures of every topic and group in dir.
func utilsStats(ctx context.Context, stdout, stderr io.Writer, dir, format string) (err error) {
	s, err := openOffline(ctx, stderr, dir, false)
	if err != nil {
		return fmt.Errorf("stats: %w", err)
	}
	defer closeOffline(s, &err)
	rep, err := collectStats(ctx, s, time.Now())
	if err != nil {
		return fmt.Errorf("stats: %w", err)
	}
	if format == "json" {
		return writeJSON(stdout, rep)
	}
	return writeStatsText(stdout, rep)
}

// collectStats reads the stats report from s; now decides which pending
// entries are expired. Lag is computed as the broker's GroupStats does.
func collectStats(ctx context.Context, s *sqlite.Store, now time.Time) (utilsStatsJSON, error) {
	rep := utilsStatsJSON{Path: s.Path(), FormatVersion: sqlite.FormatVersion, Topics: []utilsTopicJSON{}}
	var err error
	if rep.FileBytes, err = s.FileBytes(); err != nil {
		return rep, err
	}
	topics, err := s.ListTopics(ctx)
	if err != nil {
		return rep, err
	}
	for _, ti := range topics {
		counts, err := s.Counts(ctx, ti.Name)
		if err != nil {
			return rep, err
		}
		groups, err := s.ListGroups(ctx, ti.Name)
		if err != nil {
			return rep, err
		}
		tj := utilsTopicJSON{
			Name:      ti.Name,
			CreatedAt: timeJSON(ti.CreatedAt),
			Settings: settingsJSON{
				MaxAge: ti.Settings.MaxAge.String(), MaxMessages: ti.Settings.MaxMessages,
				AckWait: ti.Settings.AckWait.String(), MaxDeliver: ti.Settings.MaxDeliver,
			},
			FirstOffset: counts.FirstOffset, NextOffset: counts.NextOffset, Count: counts.Count, Bytes: counts.Bytes,
			Groups: make([]utilsGroupJSON, 0, len(groups)),
		}
		for _, g := range groups {
			tj.Groups = append(tj.Groups, groupStatsJSON(g, counts, now))
		}
		rep.Topics = append(rep.Topics, tj)
	}
	return rep, nil
}

func groupStatsJSON(g broker.GroupState, counts broker.TopicCounts, now time.Time) utilsGroupJSON {
	gj := utilsGroupJSON{Name: g.Name, CreatedAt: timeJSON(g.CreatedAt), NextOffset: g.NextOffset, AckFloor: g.AckFloor(), Pending: int64(len(g.Pending))}
	for _, p := range g.Pending {
		if !p.Deadline.After(now) {
			gj.Expired++
		}
	}
	earliest := counts.FirstOffset
	if earliest == 0 {
		earliest = counts.NextOffset
	}
	gj.Lag = max(counts.NextOffset-max(g.NextOffset, earliest), 0)
	return gj
}

func writeStatsText(w io.Writer, rep utilsStatsJSON) error {
	out := &errWriter{w: w}
	out.printf("%s: storage format %d, %d bytes\n", rep.Path, rep.FormatVersion, rep.FileBytes)
	if len(rep.Topics) == 0 {
		out.printf("No topics\n")
	}
	for _, t := range rep.Topics {
		out.printf("%s: %d message(s), %d bytes, offsets %d-%d (next %d), %d group(s); max_age %s, max_messages %d, ack_wait %s, max_deliver %d\n",
			t.Name, t.Count, t.Bytes, t.FirstOffset, max(t.NextOffset-1, 0), t.NextOffset, len(t.Groups),
			t.Settings.MaxAge, t.Settings.MaxMessages, t.Settings.AckWait, t.Settings.MaxDeliver)
		for _, g := range t.Groups {
			out.printf("  └─ %s: next %d, ack floor %d, pending %d (%d expired), lag %d\n",
				g.Name, g.NextOffset, g.AckFloor, g.Pending, g.Expired, g.Lag)
		}
	}
	return out.err
}

// errVerifyProblems is returned when verify found problems, so the command
// exits 1 after printing them.
var errVerifyProblems = errors.New("verify found problems")

// utilsVerify checks dir and prints the report; problems make it return
// errVerifyProblems. A file that fails the format check (R-29) is a
// problem, not an error.
func utilsVerify(ctx context.Context, stdout, stderr io.Writer, dir, format string) (err error) {
	var rep sqlite.VerifyReport
	s, err := openOffline(ctx, stderr, dir, true)
	switch {
	case errors.Is(err, sqlite.ErrIncompatibleStore), errors.Is(err, sqlite.ErrNeedsUpgrade):
		rep = sqlite.VerifyReport{Path: filepath.Join(dir, sqlite.FileName), FormatVersion: sqlite.FormatVersion, Problems: []string{err.Error()}}
	case err != nil:
		return fmt.Errorf("verify: %w", err)
	default:
		defer closeOffline(s, &err)
		if rep, err = s.Verify(ctx); err != nil {
			return fmt.Errorf("verify: %w", err)
		}
	}
	if format == "json" {
		err = writeJSON(stdout, rep)
	} else {
		err = writeVerifyText(stdout, rep)
	}
	if err != nil {
		return err
	}
	if !rep.OK {
		return fmt.Errorf("%w: %d", errVerifyProblems, len(rep.Problems)+rep.Omitted)
	}
	return nil
}

func writeVerifyText(w io.Writer, r sqlite.VerifyReport) error {
	out := &errWriter{w: w}
	for _, p := range r.Problems {
		out.printf("%s\n", p)
	}
	if r.Omitted > 0 {
		out.printf("... %d more problem(s) not shown\n", r.Omitted)
	}
	status := "ok"
	if !r.OK {
		status = fmt.Sprintf("%d problem(s)", len(r.Problems)+r.Omitted)
	}
	out.printf("verify: %s: %s, storage format %d, %d topic(s), %d group(s), %d message(s), %d pending\n",
		status, r.Path, r.FormatVersion, r.Topics, r.Groups, r.Messages, r.Pending)
	return out.err
}

// errWriter keeps the first write error, so printing code checks once.
type errWriter struct {
	w   io.Writer
	err error
}

func (o *errWriter) printf(format string, args ...any) {
	if o.err == nil {
		_, o.err = fmt.Fprintf(o.w, format, args...)
	}
}
