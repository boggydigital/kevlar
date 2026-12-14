//go:build unix

package kevlar

const (
	logRecordsFilename        = "_log.gob"
	lockFilename              = ".lock"
	corruptLogRecordsFilename = logRecordsFilename + ".corrupt"
)

type logRecord struct {
	Id   string
	Ts   int64
	Mt   MutationType
	Hash []byte
}

type logRecords []*logRecord
