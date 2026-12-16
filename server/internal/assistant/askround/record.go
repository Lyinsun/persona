package askround

import (
	"github.com/nwverse/persona/server/internal/assistant/askround/askroundwire"
	"github.com/nwverse/persona/server/internal/db"
)

// TodoRun is the persisted reopen/run identity captured when a question answer is claimed.
type TodoRun = askroundwire.TodoRun

// TodoRecord is the persisted record of a question that became a to-do.
type TodoRecord = askroundwire.TodoRecord

// TodoRunFromDB converts a db.TodoRun pointer into the contract representation.
func TodoRunFromDB(run *db.TodoRun) *TodoRun {
	if run == nil {
		return nil
	}
	return &TodoRun{ReopenEpoch: run.ReopenEpoch, RunEpoch: run.RunEpoch}
}

// TodoRunToDB converts a contract TodoRun pointer into a db.TodoRun pointer.
func TodoRunToDB(run *TodoRun) *db.TodoRun {
	if run == nil {
		return nil
	}
	return &db.TodoRun{ReopenEpoch: run.ReopenEpoch, RunEpoch: run.RunEpoch}
}
