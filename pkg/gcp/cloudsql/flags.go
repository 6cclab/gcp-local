package cloudsql

import (
	"fmt"
	"strconv"
	"strings"
)

func flagArguments(version string, raw any) ([]string, error) {
	if raw == nil {
		return nil, nil
	}
	list, ok := raw.([]any)
	if !ok {
		return nil, invalid("Invalid request: databaseFlags must be a list.")
	}
	supported, seen := map[string]spec{}, map[string]bool{}
	for _, item := range flags(version) {
		flag := item.(spec)
		supported[str(flag, "name")] = flag
	}
	var args []string
	for _, item := range list {
		entry, _ := item.(spec)
		name, value := str(entry, "name"), str(entry, "value")
		flag := supported[name]
		if flag == nil || seen[name] {
			return nil, invalid("Invalid request: unsupported or duplicate database flag %q for %s.", name, version)
		}
		seen[name] = true
		valid := false
		switch str(flag, "type") {
		case "BOOLEAN":
			valid = value == "on" || value == "off"
		case "INTEGER":
			n, err := strconv.ParseInt(value, 10, 64)
			lo, _ := strconv.ParseInt(str(flag, "minValue"), 10, 64)
			hi, _ := strconv.ParseInt(str(flag, "maxValue"), 10, 64)
			valid = err == nil && n >= lo && n <= hi
		case "STRING":
			for _, allowed := range flag["allowedStringValues"].([]any) {
				valid = valid || value == allowed
			}
		}
		if !valid {
			return nil, invalid("Invalid request: invalid value %q for database flag %q.", value, name)
		}
		if strings.HasPrefix(name, "cloudsql") {
			continue // handled by the connector
		}
		if versions[version].engine == pgEngine {
			args = append(args, "-c", fmt.Sprintf("%s=%s", name, value))
		} else {
			args = append(args, "--"+name+"="+value)
		}
	}
	return args, nil
}
