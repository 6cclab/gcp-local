package cloudsql

import (
	"context"
	"net/http"
)

func (s *Service) registerOperations(inst string, route func(string, func(http.ResponseWriter, *http.Request) (any, error))) {
	for action, handler := range map[string]func(string, string, spec) (spec, error){
		"clone": s.cloneInstance, "failover": s.failover, "promoteReplica": s.promoteReplica,
		"import": s.importExport("IMPORT"), "export": s.importExport("EXPORT"), "restoreBackup": s.restoreBackup,
	} {
		route("POST "+inst+"/{instance}/"+action, func(_ http.ResponseWriter, r *http.Request) (any, error) {
			req := spec{}
			if action != "promoteReplica" && r.ContentLength != 0 {
				var err error
				req, err = body(r)
				if err != nil {
					return nil, err
				}
			}
			op, err := handler(r.PathValue("project"), r.PathValue("instance"), req)
			return s.operation(op, r), err
		})
	}
	s.registerBackups(inst, route)
}

// operationInstance locks out other instance operations until work completes.
// The service lock must be held while calling it.
func (s *Service) operationInstance(project, name, kind string, work func(context.Context) error) (spec, error) {
	if err := s.instanceAvailableLocked(project, name); err != nil {
		return nil, err
	}
	op, err := s.newOpLocked(project, kind, name, "RUNNING")
	if err != nil {
		return nil, err
	}
	k := key(project, name)
	s.restarting[k] = true
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		err := work(s.ctx)
		s.mu.Lock()
		delete(s.restarting, k)
		s.mu.Unlock()
		s.finishOp(project, op, err)
	}()
	return clone(op), nil
}

func (s *Service) instanceAvailableLocked(project, name string) error {
	r, err := s.getLocked(project, name)
	if err != nil {
		return err
	}
	if s.ctx.Err() != nil || str(r.spec, "state") != stateRunnable || s.restarting[key(project, name)] {
		return &userError{409, "operationInProgress", "The instance is busy. Wait for its operation to finish."}
	}
	return nil
}

func setSecondaryZone(sp spec) {
	if str(sp, "settings", "availabilityType") != "REGIONAL" {
		delete(sp, "secondaryGceZone")
		return
	}
	if str(sp, "secondaryGceZone") != "" {
		return
	}
	zone := orDefault(str(sp, "settings", "locationPreference", "secondaryZone"), str(sp, "region")+"-c")
	if zone == str(sp, "gceZone") {
		zone = str(sp, "region") + "-c"
		if zone == str(sp, "gceZone") {
			zone = str(sp, "region") + "-b"
		}
	}
	sp["secondaryGceZone"] = zone
}

func (s *Service) failover(project, name string, req spec) (spec, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.instanceAvailableLocked(project, name); err != nil {
		return nil, err
	}
	r, err := s.getLocked(project, name)
	if err != nil {
		return nil, err
	}
	if str(r.spec, "settings", "availabilityType") != "REGIONAL" {
		return nil, invalid("Failover requires a REGIONAL instance.")
	}
	if sent := str(req, "failoverContext", "settingsVersion"); sent != "" && sent != str(r.spec, "settings", "settingsVersion") {
		return nil, &userError{412, "conditionNotMet", "Read the instance settings version again and retry."}
	}
	next := clone(r.spec)
	setSecondaryZone(next)
	next["gceZone"], next["secondaryGceZone"] = next["secondaryGceZone"], next["gceZone"]
	return s.applySettingsLocked(project, r, next, "FAILOVER")
}
