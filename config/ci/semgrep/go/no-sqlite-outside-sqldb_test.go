package test

import (
	// ok: go.no-sqlite-outside-sqldb
	"database/sql"
	// ok: go.no-sqlite-outside-sqldb
	"fmt"

	// ruleid: go.no-sqlite-outside-sqldb
	_ "modernc.org/sqlite"
	// ruleid: go.no-sqlite-outside-sqldb
	"modernc.org/sqlite/lib"
	// ruleid: go.no-sqlite-outside-sqldb
	_ "github.com/mattn/go-sqlite3"
	// ruleid: go.no-sqlite-outside-sqldb
	nc "github.com/ncruces/go-sqlite3/driver"
	// ruleid: go.no-sqlite-outside-sqldb
	. "zombiezen.com/go/sqlite"
	// ruleid: go.no-sqlite-outside-sqldb
	"github.com/glebarez/go-sqlite"
	// ruleid: go.no-sqlite-outside-sqldb
	"crawshaw.io/sqlite/sqlitex"
)

// ruleid: go.no-sqlite-outside-sqldb
import "modernc.org/sqlite"

// ruleid: go.no-sqlite-outside-sqldb
import _ "github.com/mattn/go-sqlite3"

// ruleid: go.no-sqlite-outside-sqldb
import . "crawshaw.io/sqlite"

func okRefs() {
	// ok: go.no-sqlite-outside-sqldb
	_ = sql.Open
	// ok: go.no-sqlite-outside-sqldb
	_ = fmt.Sprint("modernc.org/sqlite")
	_ = nc.Open
}
