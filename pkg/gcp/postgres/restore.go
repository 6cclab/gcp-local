package postgres

import (
	"bufio"
	"errors"
	"io"
	"strings"
)

// FilterBootstrapRoles removes role statements already handled at server
// initialization. It leaves COPY data, user objects and grants intact.
func FilterBootstrapRoles(in io.Reader, out io.Writer, admin string, existing ...string) error {
	skip := map[string]bool{}
	for _, name := range append([]string{admin}, existing...) {
		skip["CREATE ROLE "+name+";\n"] = true
		skip["DROP ROLE IF EXISTS "+name+";\n"] = true
	}
	scan := bufio.NewReader(in)
	globals := true
	for {
		line, err := scan.ReadString('\n')
		if strings.HasPrefix(line, "-- Databases") {
			globals = false
		}
		if !globals || (!skip[line] && !strings.HasPrefix(line, "ALTER ROLE "+admin+" ")) {
			if _, e := io.WriteString(out, line); e != nil {
				return e
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func DumpCommand(user, database string, options ...string) []string {
	if database == "" {
		return Command(user, "pg_dumpall", "--database=template1")
	}
	args := []string{"--dbname=" + Database(database), "--no-owner", "--no-privileges"}
	return Command(user, "pg_dump", append(args, options...)...)
}
