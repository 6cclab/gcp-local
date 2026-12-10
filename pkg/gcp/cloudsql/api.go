package cloudsql

import (
	"encoding/json"
	"errors"
	"github.com/6cclab/stackyard/pkg/gcp/postgres"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
)

// Prefix is where the Cloud SQL Admin API lives.
const Prefix = "/sql/v1beta4/"

// Handler serves the Cloud SQL Admin API (v1beta4) as Terraform and Google's
// client libraries call it. Methods that aren't emulated answer 501.
func (s *Service) Handler() (http.Handler, error) {
	mux := http.NewServeMux()
	const inst = "/sql/v1beta4/projects/{project}/instances"
	route := func(pattern string, h func(w http.ResponseWriter, r *http.Request) (any, error)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			out, err := h(w, r)
			if err != nil {
				writeError(w, err)
				return
			}
			w.Header().Set("Content-Type", "application/json; charset=UTF-8")
			json.NewEncoder(w).Encode(out)
		})
	}
	s.registerOperations(inst, route)
	base := func(r *http.Request) string { return "http://" + r.Host }

	route("POST "+inst, func(w http.ResponseWriter, r *http.Request) (any, error) {
		req, err := body(r)
		if err != nil {
			return nil, err
		}
		op, err := s.createInstance(r.PathValue("project"), req)
		return s.operation(op, r), err
	})
	route("GET "+inst, func(w http.ResponseWriter, r *http.Request) (any, error) {
		items, err := s.listInstances(r.PathValue("project"), base(r))
		return spec{"kind": "sql#instancesList", "items": items}, err
	})
	route("GET "+inst+"/{instance}", func(w http.ResponseWriter, r *http.Request) (any, error) {
		return s.getInstance(r.PathValue("project"), r.PathValue("instance"), base(r))
	})
	for _, method := range []string{"PUT", "PATCH"} {
		route(method+" "+inst+"/{instance}", func(w http.ResponseWriter, r *http.Request) (any, error) {
			req, err := body(r)
			if err != nil {
				return nil, err
			}
			op, err := s.updateInstance(r.PathValue("project"), r.PathValue("instance"), req, r.Method == "PUT")
			return s.operation(op, r), err
		})
	}
	route("DELETE "+inst+"/{instance}", func(w http.ResponseWriter, r *http.Request) (any, error) {
		op, err := s.deleteInstance(r.PathValue("project"), r.PathValue("instance"))
		return s.operation(op, r), err
	})
	route("POST "+inst+"/{instance}/restart", func(w http.ResponseWriter, r *http.Request) (any, error) {
		op, err := s.restartInstance(r.PathValue("project"), r.PathValue("instance"))
		return s.operation(op, r), err
	})

	for _, prefix := range []string{inst, "/v1/projects/{project}/instances"} {
		route("GET "+prefix+"/{instance}/connectSettings", func(_ http.ResponseWriter, r *http.Request) (any, error) { return s.connectSettings(r) })
		route("POST "+prefix+"/{action}", func(_ http.ResponseWriter, r *http.Request) (any, error) {
			name, ok := strings.CutSuffix(r.PathValue("action"), ":generateEphemeralCert")
			if !ok || name == "" {
				return nil, &userError{501, "unimplemented", "gcp-local does not emulate this Cloud SQL Admin API method."}
			}
			r.SetPathValue("instance", name)
			return s.ephemeral(r)
		})
	}
	certs := inst + "/{instance}/sslCerts"
	for _, pattern := range []string{"GET " + certs, "POST " + certs, "GET " + certs + "/{fingerprint}", "DELETE " + certs + "/{fingerprint}"} {
		route(pattern, s.clientCerts)
	}
	for _, pattern := range []string{"GET /listServerCas", "GET /serverCaCerts", "POST /rotateServerCa", "POST /addServerCa"} {
		method, path, _ := strings.Cut(pattern, " ")
		route(method+" "+inst+"/{instance}"+path, s.serverCAs)
	}

	// Databases.
	dbs := inst + "/{instance}/databases"
	route("POST "+dbs, func(w http.ResponseWriter, r *http.Request) (any, error) {
		req, err := body(r)
		if err != nil {
			return nil, err
		}
		name := str(req, "name")
		if name == "" {
			return nil, invalid("Invalid request: Missing parameter: database name.")
		}
		op, err := s.withServer(r.Context(), r.PathValue("project"), r.PathValue("instance"), "CREATE_DATABASE", func(sv Server) error {
			err := sv.CreateDatabase(r.Context(), Database{Name: name, Charset: str(req, "charset"), Collation: str(req, "collation")})
			if errors.Is(err, ErrExists) {
				return &userError{409, "conflict", "The database " + name + " already exists."}
			}
			return err
		})
		return s.operation(op, r), err
	})
	route("GET "+dbs, func(w http.ResponseWriter, r *http.Request) (any, error) {
		sv, _, err := s.server(r.Context(), r.PathValue("project"), r.PathValue("instance"))
		if err != nil {
			return nil, err
		}
		list, err := sv.Databases(r.Context())
		items := []any{}
		for _, d := range list {
			items = append(items, s.database(r, d))
		}
		return spec{"kind": "sql#databasesList", "items": items}, err
	})
	route("GET "+dbs+"/{database}", func(w http.ResponseWriter, r *http.Request) (any, error) {
		sv, _, err := s.server(r.Context(), r.PathValue("project"), r.PathValue("instance"))
		if err != nil {
			return nil, err
		}
		list, err := sv.Databases(r.Context())
		if err != nil {
			return nil, err
		}
		for _, d := range list {
			if d.Name == r.PathValue("database") {
				return s.database(r, d), nil
			}
		}
		return nil, &userError{404, "notFound", "The database does not exist."}
	})
	for _, method := range []string{"PUT", "PATCH"} {
		route(method+" "+dbs+"/{database}", func(w http.ResponseWriter, r *http.Request) (any, error) {
			return nil, &userError{501, "unimplemented", "gcp-local can't change a database's charset or collation. Create a new database."}
		})
	}
	route("DELETE "+dbs+"/{database}", func(w http.ResponseWriter, r *http.Request) (any, error) {
		op, err := s.withServer(r.Context(), r.PathValue("project"), r.PathValue("instance"), "DELETE_DATABASE", func(sv Server) error {
			err := sv.DeleteDatabase(r.Context(), r.PathValue("database"))
			if errors.Is(err, ErrNotFound) {
				return &userError{404, "notFound", "The database does not exist."}
			}
			return err
		})
		return s.operation(op, r), err
	})

	// Users: PUT and DELETE name the user in the query, as Cloud SQL does.
	users := inst + "/{instance}/users"
	route("POST "+users, func(w http.ResponseWriter, r *http.Request) (any, error) {
		req, err := body(r)
		if err != nil {
			return nil, err
		}
		u, err := s.userFrom(r, req, str(req, "host"), str(req, "name"))
		if err != nil {
			return nil, err
		}
		op, err := s.withServer(r.Context(), r.PathValue("project"), r.PathValue("instance"), "CREATE_USER", func(sv Server) error {
			err := s.createUser(r, sv, u, orDefault(str(req, "type"), builtin), str(req, "password"))
			if errors.Is(err, ErrExists) {
				return &userError{409, "conflict", "The user " + u.Name + " already exists."}
			}
			return err
		})
		return s.operation(op, r), err
	})
	route("GET "+users, func(w http.ResponseWriter, r *http.Request) (any, error) {
		list, err := s.users(r)
		items := []any{}
		for _, u := range list {
			items = append(items, s.user(r, u))
		}
		return spec{"kind": "sql#usersList", "items": items}, err
	})
	route("GET "+users+"/{user}", func(w http.ResponseWriter, r *http.Request) (any, error) {
		list, err := s.users(r)
		if err != nil {
			return nil, err
		}
		for _, u := range list {
			info := s.user(r, u)
			name, host := r.PathValue("user"), r.URL.Query().Get("host")
			if (u.Name == name || str(info, "iamEmail") == name) && (host == "" || host == u.Host) {
				return info, nil
			}
		}
		return nil, &userError{404, "notFound", "The user does not exist."}
	})
	route("PUT "+users, func(w http.ResponseWriter, r *http.Request) (any, error) {
		req, err := body(r)
		if err != nil {
			return nil, err
		}
		q := r.URL.Query()
		u, err := s.userFrom(r, req, q.Get("host"), q.Get("name"))
		if err != nil {
			return nil, err
		}
		op, err := s.withServer(r.Context(), r.PathValue("project"), r.PathValue("instance"), "UPDATE_USER", func(sv Server) error {
			if p, ok := req["password"].(string); ok {
				if s.userType(r.PathValue("project"), r.PathValue("instance"), u) != builtin {
					return invalid("Invalid request: IAM database users cannot have a password.")
				}
				if err := sv.SetPassword(r.Context(), u, p); errors.Is(err, ErrNotFound) {
					return &userError{404, "notFound", "The user does not exist."}
				} else if err != nil {
					return err
				}
			}
			return nil
		})
		return s.operation(op, r), err
	})
	route("DELETE "+users, func(w http.ResponseWriter, r *http.Request) (any, error) {
		q := r.URL.Query()
		u, err := s.userFrom(r, nil, q.Get("host"), q.Get("name"))
		if err != nil {
			return nil, err
		}
		op, err := s.withServer(r.Context(), r.PathValue("project"), r.PathValue("instance"), "DELETE_USER", func(sv Server) error {
			err := s.deleteUser(r, sv, u)
			if errors.Is(err, ErrNotFound) {
				return &userError{404, "notFound", "The user does not exist."}
			}
			return err
		})
		return s.operation(op, r), err
	})

	// Operations, tiers and flags.
	ops := "/sql/v1beta4/projects/{project}/operations"
	route("GET "+ops+"/{operation}", func(w http.ResponseWriter, r *http.Request) (any, error) {
		op, err := s.getOp(r.PathValue("project"), r.PathValue("operation"))
		return s.operation(op, r), err
	})
	route("GET "+ops, func(w http.ResponseWriter, r *http.Request) (any, error) {
		list, err := s.listOps(r.PathValue("project"), r.URL.Query().Get("instance"))
		items := []any{}
		for _, op := range list {
			items = append(items, s.operation(op, r))
		}
		return spec{"kind": "sql#operationsList", "items": items}, err
	})
	route("GET /sql/v1beta4/projects/{project}/tiers", func(w http.ResponseWriter, r *http.Request) (any, error) {
		return spec{"kind": "sql#tiersList", "items": tiers()}, nil
	})
	route("GET /sql/v1beta4/flags", func(w http.ResponseWriter, r *http.Request) (any, error) {
		return spec{"kind": "sql#flagsList", "items": flags(r.URL.Query().Get("databaseVersion"))}, nil
	})

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, &userError{501, "unimplemented", "gcp-local doesn't emulate this Cloud SQL Admin API method (" + r.Method + " " + r.URL.Path + ")."})
	})
	return mux, nil
}

// body reads a request's JSON object.
func body(r *http.Request) (spec, error) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	req := spec{}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return req, nil
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, invalid("Invalid request: the body isn't a JSON object (%v).", err)
	}
	return req, nil
}

// userFrom checks the user a request names and returns it. MySQL users have
// a host, which defaults to any; PostgreSQL users have none.
func (s *Service) userFrom(r *http.Request, req spec, host, name string) (User, error) {
	if name == "" {
		return User{}, invalid("Invalid request: Missing parameter: user name.")
	}
	switch t := str(req, "type"); t {
	case "", builtin, iamUser, iamServiceAccount, iamGroup:
	default:
		return User{}, invalid("Invalid request: unsupported user type %q.", t)
	}
	project, instance := r.PathValue("project"), r.PathValue("instance")
	s.mu.Lock()
	defer s.mu.Unlock()
	row, err := s.getLocked(project, instance)
	if err != nil {
		return User{}, err
	}
	if versions[str(row.spec, "databaseVersion")].engine.name == "mysql" {
		if name == "gcp_local_replication" {
			return User{}, invalid("The database user name is reserved.")
		}

		if host == "" {
			host = "%"
		}
		if r.Method == http.MethodPut || r.Method == http.MethodDelete {
			db, _ := s.db(project)
			var stored string
			if strings.Contains(name, "@") {
				lookup := name
				if strings.HasSuffix(lookup, ".iam") {
					lookup += ".gserviceaccount.com"
				}
				if db.QueryRow("SELECT name FROM sql_iam_users WHERE instance=? AND host=? AND iam_email=?", instance, host, lookup).Scan(&stored) == nil {
					name = stored
				}
			}
		}
		return User{Name: name, Host: host}, nil
	}

	return User{Name: name}, nil
}

func (s *Service) database(r *http.Request, d Database) spec {
	project, instance := r.PathValue("project"), r.PathValue("instance")
	return spec{
		"kind": "sql#database", "name": d.Name, "charset": d.Charset, "collation": d.Collation,
		"instance": instance, "project": project,
		"selfLink": "http://" + r.Host + Prefix + "projects/" + project + "/instances/" + instance + "/databases/" + d.Name,
	}
}

func (s *Service) user(r *http.Request, u User) spec {
	project, instance := r.PathValue("project"), r.PathValue("instance")
	typ, email := s.userIAM(project, instance, u)
	out := spec{"kind": "sql#user", "name": u.Name, "type": typ, "instance": instance, "project": project}
	if email != "" {
		out["iamEmail"] = email
	}
	if u.Host != "" {
		out["host"] = u.Host
	}
	return out
}

// operation adds an operation's links.
func (s *Service) operation(op spec, r *http.Request) spec {
	if op == nil {
		return nil
	}
	op = clone(op)
	base := "http://" + r.Host + Prefix + "projects/" + str(op, "targetProject")
	op["selfLink"] = base + "/operations/" + str(op, "name")
	op["targetLink"] = base + "/instances/" + str(op, "targetId")
	return op
}

func writeError(w http.ResponseWriter, err error) {
	ue := &userError{500, "internalError", err.Error()}
	errors.As(err, &ue)
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	w.WriteHeader(ue.Code)
	status := map[int]string{400: "INVALID_ARGUMENT", 403: "PERMISSION_DENIED", 404: "NOT_FOUND", 409: "ABORTED", 412: "FAILED_PRECONDITION", 501: "UNIMPLEMENTED", 503: "UNAVAILABLE"}[ue.Code]
	json.NewEncoder(w).Encode(spec{"error": spec{
		"code": ue.Code, "message": ue.Message, "status": status,
		"errors": []any{spec{"message": ue.Message, "domain": "global", "reason": ue.Reason}},
	}})
}

// tiers lists the machine types Terraform may name. They are only recorded:
// every server gets what Docker gives it.
func tiers() []any {
	regions := []any{"europe-west1", "europe-west4", "us-central1", "us-east1", "us-west1"}
	var out []any
	for _, t := range []struct {
		name string
		ram  int64
	}{{"db-f1-micro", 655360000}, {"db-g1-small", 1782579200}, {"db-custom-1-3840", 4026531840}, {"db-custom-2-7680", 8053063680}, {"db-custom-4-15360", 16106127360}} {
		out = append(out, spec{"kind": "sql#tier", "tier": t.name, "RAM": itoa(t.ram), "DiskQuota": "107374182400", "region": regions})
	}
	return out
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// flags lists database flags for a version.
func flags(version string) []any {
	var out []any
	add := func(name, typ string, extra spec) {
		f := spec{"kind": "sql#flag", "name": name, "type": typ, "appliesTo": []any{version}}
		for k, v := range extra {
			f[k] = v
		}
		out = append(out, f)
	}
	if version == "" {
		var names []string
		for v := range versions {
			names = append(names, v)
		}
		sort.Strings(names)
		byName := map[string]spec{}
		for _, v := range names {
			for _, item := range flags(v) {
				f := item.(spec)
				name := str(f, "name")
				if prev := byName[name]; prev != nil {
					prev["appliesTo"] = append(prev["appliesTo"].([]any), v)
				} else {
					byName[name] = f
					out = append(out, f)
				}
			}
		}
		return out
	}
	switch versions[version].engine.name {
	case "postgres":
		for _, flag := range postgres.IntegerFlags() {
			extra := spec{"minValue": strconv.FormatInt(flag.Min, 10), "maxValue": strconv.FormatInt(flag.Max, 10)}
			if flag.Restart {
				extra["requiresRestart"] = true
			}
			add(flag.Name, "INTEGER", extra)
		}
		for _, name := range []string{"log_checkpoints", "log_connections", "log_disconnections", "log_lock_waits"} {
			add(name, "BOOLEAN", nil)
		}
		// Sets wal_level=logical, as on Cloud SQL, so the server can feed logical replication.
		add("cloudsql.logical_decoding", "BOOLEAN", spec{"requiresRestart": true})
	case "mysql":
		add("max_connections", "INTEGER", spec{"minValue": "1", "maxValue": "100000"})
		add("slow_query_log", "BOOLEAN", nil)
		add("performance_schema", "BOOLEAN", spec{"requiresRestart": true})
		add("character_set_server", "STRING", spec{"allowedStringValues": []any{"utf8", "utf8mb4", "latin1"}, "requiresRestart": true})
		add("collation_server", "STRING", nil)
		add("default_time_zone", "STRING", spec{"requiresRestart": true})
		add("binlog_row_image", "STRING", spec{"allowedStringValues": []any{"full", "minimal", "noblob"}})
		// Ranges are MySQL's own (dev.mysql.com/doc/refman/8.0/en/server-system-variables.html).
		add("binlog_expire_logs_seconds", "INTEGER", spec{"minValue": "0", "maxValue": "4294967295"})
		add("max_allowed_packet", "INTEGER", spec{"minValue": "1024", "maxValue": "1073741824"})
		for _, name := range []string{"net_read_timeout", "net_write_timeout", "wait_timeout"} {
			add(name, "INTEGER", spec{"minValue": "1", "maxValue": "31536000"})
		}
	}
	if e := versions[version].engine; e == pgEngine || e == mysqlEngine {
		add("cloudsql.iam_authentication", "BOOLEAN", nil)
		add("cloudsql_iam_authentication", "BOOLEAN", nil)
	}
	sort.Slice(out, func(i, j int) bool { return str(out[i].(spec), "name") < str(out[j].(spec), "name") })
	return out
}
