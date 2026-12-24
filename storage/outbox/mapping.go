package outbox

import (
	"errors"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yshengliao/gortexa/storage/internal/pgmapping"
)

// Mapping names columns and text states in an existing table. Sequence must
// be unique and reflect enqueue order. ID is text or UUID. Payload may be
// exactly bytea or JSONB, excluding domains. JSONB preserves values, not
// the original encoding.
// Key is the text ordering key. Set both metadata columns or neither.
type Mapping struct {
	Sequence, ID, Key, Payload, State, Attempts, Version, DueAt, Until, DeliveredAt string
	AggregateType, EventType                                                        string
	Pending, Parked, Delivered                                                      string
	// JSONB sends JSON text instead of the default bytea encoding.
	JSONB bool
	// SkipParked permits later messages to overtake a parked predecessor.
	// Redriving it can therefore deliver events out of order.
	SkipParked bool
}

// Event carries required application metadata alongside the stable message ID.
type Event struct {
	Message
	AggregateType, EventType string
}

var defaultMapping = Mapping{
	Sequence: "seq", ID: "id", Key: "ordering_key", Payload: "payload", State: "state",
	Attempts: "attempts", Version: "version", DueAt: "due_at", Until: "lease_until", DeliveredAt: "delivered_at",
	Pending: "pending", Parked: "parked", Delivered: "delivered",
}

// NewMapped uses a caller-managed table. Writers sharing an ordering key must
// use the same table identifier and ordering policy. Use EnqueueEvent and
// DispatchEvent when the table requires aggregate and event types.
func NewMapped(pool *pgxpool.Pool, c Config, m Mapping) (*Store, error) {
	return newStore(pool, c, m, true)
}

type statements struct {
	enqueue, claim, finish, counts, parked, redrive, prune string
}

func compile(table string, m Mapping) (statements, error) {
	if !pgmapping.Valid(m.Pending) || !pgmapping.Valid(m.Parked) || !pgmapping.Valid(m.Delivered) ||
		m.Pending == m.Parked || m.Pending == m.Delivered || m.Parked == m.Delivered {
		return statements{}, errors.New("outbox: three distinct states required")
	}
	fields := map[string]string{
		"seq": m.Sequence, "id": m.ID, "key": m.Key, "payload": m.Payload, "state": m.State,
		"attempts": m.Attempts, "version": m.Version, "due": m.DueAt, "until": m.Until, "sent": m.DeliveredAt,
	}
	var columns, values, returning string
	if m.AggregateType != "" || m.EventType != "" {
		fields["aggregate"] = m.AggregateType
		fields["event"] = m.EventType
		columns = ",@aggregate@,@event@"
		values = ",$5,$6"
		returning = ",w.@aggregate@,w.@event@"
	}
	names, err := pgmapping.Columns(table, fields)
	if err != nil {
		return statements{}, err
	}
	// Only fixed template fragments are interpolated. State labels are bound.
	payloadType := "pg_catalog.bytea"
	if m.JSONB {
		payloadType = "pg_catalog.jsonb"
	}
	// An explicit parameter type prevents bytea escape decoding of JSON.
	// Check the target too: PostgreSQL permits assignment casts to text.
	return statements{
		enqueue: names.Replace("INSERT INTO @table@ (@id@,@key@,@payload@,@state@" + columns +
			") SELECT $1,$2,$3::" + payloadType + ",$4" + values +
			" WHERE pg_catalog.pg_typeof((NULL::@table@).@payload@)='" + payloadType + "'::pg_catalog.regtype"),
		claim: names.Replace(`WITH candidate AS (
  SELECT q.@seq@ AS ticket FROM @table@ q
  WHERE q.@state@=$2 AND q.@due@<=clock_timestamp()
   AND (q.@until@ IS NULL OR q.@until@<=clock_timestamp())
   AND (q.@key@='' OR NOT EXISTS (
    SELECT 1 FROM @table@ prior WHERE prior.@key@=q.@key@
     AND prior.@seq@<q.@seq@ AND prior.@state@<>$3 AND (NOT $4::boolean OR prior.@state@<>$5)))
  ORDER BY q.@due@,q.@seq@ LIMIT 1 FOR UPDATE OF q SKIP LOCKED
 ) UPDATE @table@ w SET @version@=w.@version@+1,
 @until@=clock_timestamp()+$1::bigint * interval '1 microsecond'
 FROM candidate WHERE w.@seq@=candidate.ticket
 RETURNING w.@id@::text,w.@key@,w.@payload@,w.@seq@,w.@version@,w.@attempts@` + returning),
		finish: names.Replace(`WITH locked AS MATERIALIZED (
 SELECT @seq@ AS ticket,@until@ AS expires FROM @table@ WHERE @seq@=$1 AND @version@=$2 AND @state@=$5 FOR UPDATE
 ) UPDATE @table@ w SET @state@=$3,@until@=NULL,@attempts@=w.@attempts@+1,
 @due@=clock_timestamp()+$4::bigint * interval '1 microsecond',
 @sent@=CASE WHEN $3=$6 THEN clock_timestamp() END
 FROM locked WHERE w.@seq@=locked.ticket AND locked.expires>clock_timestamp()`),
		counts:  names.Replace("SELECT count(*) FILTER (WHERE @state@=$1),count(*) FILTER (WHERE @state@=$2) FROM @table@ WHERE @state@<>$3"),
		parked:  names.Replace("SELECT @id@::text FROM @table@ WHERE @state@=$2 ORDER BY @seq@ LIMIT $1"),
		redrive: names.Replace("UPDATE @table@ SET @state@=$2,@attempts@=0,@due@=clock_timestamp() WHERE @state@=$3 AND @id@=$1"),
		prune: names.Replace(`DELETE FROM @table@ WHERE @seq@ IN (
 SELECT @seq@ FROM @table@ WHERE @state@=$3
 AND @sent@<=clock_timestamp()-$1::bigint * interval '1 microsecond'
 ORDER BY @sent@,@seq@ LIMIT $2 FOR UPDATE SKIP LOCKED)`),
	}, nil
}
