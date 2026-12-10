package runlog

import (
	"encoding/json"
	"os"
	"time"
)

// AppendNote adds a cleanup note to a finished run without reopening its
// lifecycle or truncating its log. Only the deferred reap worker calls it.
func (s *Store) AppendNote(runID, text string) error {
	records, err := s.Records(runID)
	if err != nil {
		return err
	}
	var seq uint64
	if len(records) > 0 {
		seq = records[len(records)-1].Seq
	}
	f, err := os.OpenFile(s.LogPath(runID), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	err = json.NewEncoder(f).Encode(Record{RunID: runID, Seq: seq + 1, At: time.Now(), Source: SourceRunner, Kind: string(KindNote), Text: text})
	closeErr := f.Close()
	if err != nil {
		return err
	}
	return closeErr
}
