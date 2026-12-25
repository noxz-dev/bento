package postgres_test

import (
	"context"
	"net"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgtype"

	"bento/internal/core"
	"bento/internal/driver"
)

// answers is a server without a container. It returns one row to every query
// that contains the key, and nothing to all others.
type answers map[string][]any

func (a answers) open(t *testing.T, dep core.Dependency) core.Driver {
	t.Helper()
	dep.Name, dep.Engine, dep.Ports = "postgres", core.EnginePostgres, []int{5432}
	d, err := driver.NewFactory(core.Naming{Prefix: "env"}).Open(t.Context(), dep, core.ServerTarget{
		Addr: func(int) string { return "server.invalid:5432" }, AdminUser: "admin", AdminPass: "secret",
		Dial: func(context.Context, string, string) (net.Conn, error) {
			near, far := net.Pipe()
			go a.serve(far)
			return near, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func (a answers) row(query string) []any {
	for part, row := range a {
		if strings.Contains(query, part) {
			return row
		}
	}
	return nil
}

func (a answers) serve(conn net.Conn) {
	defer conn.Close()
	b := pgproto3.NewBackend(conn, conn)
	if _, err := b.ReceiveStartupMessage(); err != nil {
		return
	}
	b.Send(&pgproto3.AuthenticationOk{})
	b.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	types := pgtype.NewMap()
	prepared := map[string]string{}
	var row []any
	var fields []pgproto3.FieldDescription
	describe := func(query string, formats []int16) {
		row = a.row(query)
		fields = make([]pgproto3.FieldDescription, len(row))
		for i, value := range row {
			kind, _ := types.TypeForValue(value)
			fields[i].DataTypeOID = kind.OID
			if formats != nil {
				fields[i].Format = formats[i]
			}
		}
	}
	for b.Flush() == nil {
		message, err := b.Receive()
		if err != nil {
			return
		}
		switch m := message.(type) {
		case *pgproto3.Query:
			b.Send(&pgproto3.CommandComplete{CommandTag: []byte("OK")})
			b.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		case *pgproto3.Parse:
			prepared[m.Name] = m.Query
			describe(m.Query, nil)
			b.Send(&pgproto3.ParseComplete{})
		case *pgproto3.Bind:
			describe(prepared[m.PreparedStatement], m.ResultFormatCodes)
			b.Send(&pgproto3.BindComplete{})
		case *pgproto3.Describe:
			if m.ObjectType == 'S' {
				b.Send(&pgproto3.ParameterDescription{ParameterOIDs: make([]uint32, strings.Count(prepared[m.Name], "$"))})
			}
			b.Send(&pgproto3.RowDescription{Fields: fields})
		case *pgproto3.Execute:
			if row != nil {
				values := make([][]byte, len(row))
				for i, value := range row {
					values[i], _ = types.Encode(fields[i].DataTypeOID, fields[i].Format, value, nil)
				}
				b.Send(&pgproto3.DataRow{Values: values})
			}
			b.Send(&pgproto3.CommandComplete{CommandTag: []byte("OK")})
		case *pgproto3.Sync:
			b.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		}
	}
}

// The host of the tenant is lost, so its login has to go whatever else is wrong.
func TestRotateWithAnExtensionAddedLater(t *testing.T) {
	server := answers{
		"rolsuper":        {true, true},
		"pg_get_userbyid": {"env_abc123"},
		"pg_extension":    {"citext"}, // is missing
	}
	d := server.open(t, core.Dependency{Extensions: []string{"citext"}})
	tenant := core.Tenant{Env: "abc123", Databases: []string{"app"}, Password: "new"}
	if err := d.Create(t.Context(), tenant); !core.IsReason(err, core.ReasonDataResetRequired) {
		t.Errorf("create: %v", err)
	}
	if err := d.Rotate(t.Context(), tenant); err != nil {
		t.Errorf("rotate: %v", err)
	}
}

func TestIgnoresTheEnvironment(t *testing.T) {
	for name, value := range map[string]string{
		"PGTARGETSESSIONATTRS": "read-only", "PGCONNECT_TIMEOUT": "abc", "PGPORT": "abc", "PGCHANNELBINDING": "abc", "PGREQUIREAUTH": "scram-sha-256",
		"PGMINPROTOCOLVERSION": "3.2", "PGMAXPROTOCOLVERSION": "abc", "PGSSLCERTMODE": "abc", "PGSSLNEGOTIATION": "direct", "PGSSLROOTCERT": "missing", "PGSSLMODE": "abc", "PGOPTIONS": "-c role=other",
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, value)
			var server answers
			if err := server.open(t, core.Dependency{}).Check(t.Context()); err != nil {
				t.Error(err)
			}
		})
	}
}
