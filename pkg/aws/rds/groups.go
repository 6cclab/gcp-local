package rds

import (
	"errors"
	"log"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/containers/dbserver"
)

func (q session) createGroup(kind string, in fields) (fields, error) {
	name := strings.ToLower(in.str(identifiers[kind]))
	r, err := q.lookupNew(kind, name)
	if err != nil {
		return nil, err
	}
	switch kind {
	case "pg", "cluster-pg":
		wanted := in.str("DBParameterGroupFamily")
		supported := false
		for engine, versions := range engines {
			if strings.HasPrefix(engine, "aurora-") != (kind == "cluster-pg") {
				continue
			}
			for _, v := range versions {
				supported = supported || family(engine, v.version) == wanted
			}
		}
		if !supported || in.str("Description") == "" {
			return nil, invalid("A supported DBParameterGroupFamily and Description are required.")
		}
	case "subgrp":
		if len(listStrings(in["SubnetIds"])) < 2 || in.str("DBSubnetGroupDescription") == "" {
			return nil, invalid("DBSubnetGroupDescription and at least two subnets are required.")
		}
	case "og":
		if len(engines[in.str("EngineName")]) == 0 || in.str("MajorEngineVersion") == "" || in.str("OptionGroupDescription") == "" {
			return nil, invalid("EngineName, MajorEngineVersion and OptionGroupDescription are required.")
		}
	}
	r.Data = in
	r.Data[identifiers[kind]] = name
	if err := q.save(r); err != nil {
		return nil, err
	}
	return q.result(r)
}

func (q session) modifyGroup(r *resource, in fields) (fields, error) {
	switch r.Kind {
	case "pg", "cluster-pg":
		return q.updateParameters(r, in, false)
	case "subgrp":
		if subnets, ok := in["SubnetIds"]; ok {
			if len(listStrings(subnets)) < 2 {
				return nil, invalid("At least two subnets are required.")
			}
			r.Data["SubnetIds"] = subnets
		}
		if desc := in.str("DBSubnetGroupDescription"); desc != "" {
			r.Data["DBSubnetGroupDescription"] = desc
		}
	case "og":
		options := listMaps(r.Data["Options"])
		for _, name := range listStrings(in["OptionsToRemove"]) {
			options = slices.DeleteFunc(options, func(option fields) bool { return option.str("OptionName") == name })
		}
		for _, option := range listMaps(in["OptionsToInclude"]) {
			name := option.str("OptionName")
			options = slices.DeleteFunc(options, func(old fields) bool { return old.str("OptionName") == name })
			for _, entry := range []struct{ key, id string }{{"DBSecurityGroupMemberships", "DBSecurityGroupName"}, {"VpcSecurityGroupMemberships", "VpcSecurityGroupId"}} {
				var memberships []fields
				for _, id := range listStrings(option[entry.key]) {
					memberships = append(memberships, fields{entry.id: id, "Status": "active"})
				}
				option[entry.key] = memberships
			}
			options = append(options, option)
		}
		r.Data["Options"] = options
	}
	if err := q.save(r); err != nil {
		return nil, err
	}
	return q.result(r)
}

func (q session) deleteGroup(r *resource) error {
	rows, err := q.resources("")
	if err != nil {
		return err
	}
	for _, db := range rows {
		if db.Kind != "db" && db.Kind != "cluster" {
			continue
		}
		if db.Data.str(identifiers[r.Kind]) == r.Name {
			return protocol.Errorf(400, "Invalid"+faults[r.Kind]+"State", "The group %s is in use.", r.Name)
		}
	}
	return q.erase(r)
}

func (q session) parameterGroupName(r *resource, kind string) string {
	return fallback(r.Data.str(identifiers[kind]), "default."+family(r.Data.str("Engine"), r.Data.str("EngineVersion")))
}

func (q session) validateGroups(r *resource) error {
	for _, kind := range []string{"pg", "cluster-pg", "subgrp", "og"} {
		name := r.Data.str(identifiers[kind])
		if name == "" || name == "default" || strings.HasPrefix(name, "default.") || strings.HasPrefix(name, "default:") {
			continue
		}
		group, err := q.get(kind, name)
		if err != nil {
			return err
		}
		if (kind == "pg" || kind == "cluster-pg") && group.Data.str("DBParameterGroupFamily") != family(r.Data.str("Engine"), r.Data.str("EngineVersion")) {
			return invalid("The DB parameter group family does not match the DB engine version.")
		}
		r.Data[identifiers[kind]] = group.Name
	}
	return nil
}

func (q session) parameters(kind, op string, in fields) (fields, error) {
	name := in.str(identifiers[kind])
	if strings.HasPrefix(op, "Describe") && strings.HasPrefix(name, "default.") {
		return fields{}, nil
	}
	r, err := q.get(kind, name)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(op, "Reset") {
		return q.updateParameters(r, in, true)
	}
	marker, limit, err := page(in)
	if err != nil {
		return nil, err
	}
	out := []fields{}
	next := ""
	for _, p := range listMaps(r.Data["Parameters"]) {
		if p.str("ParameterName") <= marker || (in.str("Source") != "" && in.str("Source") != p.str("Source")) {
			continue
		}
		if len(out) == limit {
			next = pageMarker(out[len(out)-1].str("ParameterName"))
			break
		}
		out = append(out, p)
	}
	result := fields{"Parameters": out}
	if next != "" {
		result["Marker"] = next
	}
	return result, nil
}

var parameterName = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_.]*$`)

func (q session) updateParameters(group *resource, in fields, reset bool) (fields, error) {
	values := listMaps(group.Data["Parameters"])
	changes := listMaps(in["Parameters"])
	if reset && in.flag("ResetAllParameters") {
		changes = values
		values = nil
	}
	for _, p := range changes {
		name := p.str("ParameterName")
		method := fallback(p.str("ApplyMethod"), "immediate")
		if !parameterName.MatchString(name) || (method != "immediate" && method != "pending-reboot") {
			return nil, invalid("Invalid parameter name or apply method.")
		}
		values = slices.DeleteFunc(values, func(old fields) bool { return old.str("ParameterName") == name })
		p["ApplyMethod"] = method
		p["Source"] = "user"
		p["IsModifiable"] = true
		p["ApplyType"] = "dynamic"
		if method == "pending-reboot" {
			p["ApplyType"] = "static"
		}
		if !reset {
			values = append(values, p)
		}
	}
	slices.SortFunc(values, func(a, b fields) int { return strings.Compare(a.str("ParameterName"), b.str("ParameterName")) })
	group.Data["Parameters"] = values
	if err := q.save(group); err != nil {
		return nil, err
	}
	rows, err := q.resources("")
	if err != nil {
		return nil, err
	}
	for _, db := range rows {
		if !ownsServer(db) || db.Data.str(identifiers[group.Kind]) != group.Name {
			continue
		}
		queued := listMaps(db.Data["_ParameterResets"])
		for _, p := range changes {
			name := p.str("ParameterName")
			queued = slices.DeleteFunc(queued, func(old fields) bool { return old.str("ParameterName") == name })
			if p.str("ApplyMethod") == "pending-reboot" {
				db.Data["_PendingParameters"] = true
				if reset {
					queued = append(queued, p)
				}
			} else if reset {
				q.setParameter(db, p, true)
			}
		}
		db.Data["_ParameterResets"] = queued
		if err := q.applyParameters(db, false); err != nil {
			return nil, err
		}
		if err := q.save(db); err != nil {
			return nil, err
		}
	}
	return fields{identifiers[group.Kind]: group.Name}, nil
}

func (q session) applyParameters(r *resource, reboot bool) error {
	if !ownsServer(r) {
		return nil
	}
	kind := "pg"
	if r.Kind == "cluster" {
		kind = "cluster-pg"
	}
	if reboot {
		delete(r.Data, "_PendingParameters")
		for _, p := range listMaps(r.Data["_ParameterResets"]) {
			q.setParameter(r, p, true)
		}
		delete(r.Data, "_ParameterResets")
	}
	groupName := q.parameterGroupName(r, kind)
	if strings.HasPrefix(groupName, "default.") {
		return nil
	}
	group, err := q.get(kind, groupName)
	if err != nil {
		return err
	}
	for _, p := range listMaps(group.Data["Parameters"]) {
		if reboot || p.str("ApplyMethod") != "pending-reboot" {
			q.setParameter(r, p, false)
		}
	}
	return nil
}

func (q session) setParameter(r *resource, p fields, reset bool) {
	run := q.runs[q.containerName(r)]
	if run == nil || run.db == nil {
		return
	}
	name, value := p.str("ParameterName"), p.str("ParameterValue")
	if !parameterName.MatchString(name) {
		return
	}
	var err error
	if run.engine == "postgres" {
		// Limit settings to parameters PostgreSQL exposes and prevent changes to
		// the local server's network, storage and authentication plumbing.
		var category string
		err = run.db.QueryRowContext(q.ctx, "SELECT category FROM pg_settings WHERE name=$1", name).Scan(&category)
		if err != nil || category == "File Locations" || strings.HasPrefix(category, "Connections and Authentication / SSL") ||
			strings.HasSuffix(name, "preload_libraries") || strings.HasSuffix(name, "_command") {
			return
		}
		switch name {
		case "listen_addresses", "port", "unix_socket_directories", "unix_socket_group", "unix_socket_permissions":
			return
		}
		if reset {
			_, err = run.db.ExecContext(q.ctx, "ALTER SYSTEM RESET "+name)
		} else {
			err = dbserver.ExecFormat(q.ctx, run.db, "ALTER SYSTEM SET "+name+" = %L", value)
		}
		if err == nil {
			_, err = run.db.ExecContext(q.ctx, "SELECT pg_reload_conf()")
		}
	} else {
		switch strings.ToLower(name) {
		case "read_only", "super_read_only", "offline_mode", "require_secure_transport", "init_connect":
			return
		}
		if reset {
			_, err = run.db.ExecContext(q.ctx, "SET GLOBAL "+name+" = DEFAULT")
		} else {
			var arg any = value
			if n, e := strconv.ParseInt(value, 10, 64); e == nil {
				arg = n
			}
			_, err = run.db.ExecContext(q.ctx, "SET GLOBAL "+name+" = ?", arg)
		}
	}
	if err != nil && !errors.Is(err, q.ctx.Err()) {
		log.Printf("rds: %s: could not apply parameter %s: %v", r.Name, name, err)
	}
}
