package devicewire

// OrcaTabsReset is the manager's low-count re-arm threshold for high tab reminders. The node uses the same value as
// its repeat floor: unchanged counts below it need no repeated event, while at or above it periodic repeats let the
// manager retry a failed setting read. The manager still deduplicates reminders within a high episode.
const OrcaTabsReset = 150
