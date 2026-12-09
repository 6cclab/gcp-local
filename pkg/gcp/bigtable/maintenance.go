package bigtable

import (
	"context"
	"database/sql"
	"log"
	"strings"
	"time"

	pb "cloud.google.com/go/bigtable/admin/apiv2/adminpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

func backupFrequency(policy *pb.Table_AutomatedBackupPolicy) time.Duration {
	if frequency := policy.GetFrequency(); frequency != nil {
		return frequency.AsDuration()
	}
	return 24 * time.Hour
}

func backupRetention(policy *pb.Table_AutomatedBackupPolicy) time.Duration {
	if retention := policy.GetRetentionPeriod(); retention != nil {
		return retention.AsDuration()
	}
	return 72 * time.Hour
}

// Tick expires backups, snapshots and stream records and runs automated backups.
func (s *Service) Tick(ctx context.Context) error {
	defer s.signalChanges()
	s.resourceMu.Lock()
	defer s.resourceMu.Unlock()
	projects, err := gcplocal.ListProjects(s.stateDir)
	if err != nil {
		return err
	}
	now := s.opts.Now()
	for _, project := range projects {
		s.mu.Lock()
		db, err := s.db(project)
		s.mu.Unlock()
		if err != nil {
			return err
		}
		if err := gcplocal.PurgeExpired(db, now); err != nil {
			return err
		}
		if _, err := db.ExecContext(ctx, `DELETE FROM bt_changes WHERE expire_time<=?`, now.UnixNano()); err != nil {
			return err
		}
		if err := s.runAutomatedBackups(ctx, db, now); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) runAutomatedBackups(ctx context.Context, db *sql.DB, now time.Time) error {
	rows, err := db.QueryContext(ctx, `SELECT name,spec,next_run FROM proxy_resources
		WHERE next_run<=? AND name LIKE '%/settings/default' ORDER BY next_run,name`, now.UnixNano())
	if err != nil {
		return err
	}
	type run struct {
		key      string
		settings *pb.Table
		at       int64
	}
	var due []run
	for rows.Next() {
		item := run{settings: &pb.Table{}}
		var raw []byte
		if err := rows.Scan(&item.key, &raw, &item.at); err != nil {
			rows.Close()
			return err
		}
		if err := proto.Unmarshal(raw, item.settings); err != nil {
			rows.Close()
			return err
		}
		due = append(due, item)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, item := range due {
		policy := item.settings.GetAutomatedBackupPolicy()
		if policy == nil || policy.Disabled {
			continue
		}
		instance, id, err := parseChild(item.settings.Name, "tables")
		if err != nil {
			return err
		}
		clusters, err := list(db, "bt_clusters", instance.String()+"/clusters/", func() *pb.Cluster { return &pb.Cluster{} })
		if err != nil {
			return err
		}
		failed := false
		for _, cluster := range clusters {
			if !backupLocationMatches(cluster, policy.GetLocations()) {
				continue
			}
			_, err := s.createBackup(ctx, cluster.Name, "auto-"+id+"-"+time.Unix(0, item.at).UTC().Format("20060102-150405"), &pb.Backup{
				SourceTable: item.settings.Name, ExpireTime: timestamppb.New(now.Add(backupRetention(policy))),
			})
			if code := status.Code(err); code != codes.OK && code != codes.AlreadyExists && code != codes.NotFound {
				log.Printf("bigtable: automated backup for %s: %v", item.settings.Name, err)
				failed = true
			}
		}
		if !failed {
			if _, err := db.ExecContext(ctx, `UPDATE proxy_resources SET next_run=? WHERE name=? AND next_run=?`,
				now.Add(backupFrequency(policy)).UnixNano(), item.key, item.at); err != nil {
				return err
			}
		}
	}
	return nil
}

func backupLocationMatches(cluster *pb.Cluster, locations []string) bool {
	if len(locations) == 0 {
		return true
	}
	zone := cluster.GetLocation()[strings.LastIndex(cluster.GetLocation(), "/")+1:]
	region := zone
	if dash := strings.LastIndex(zone, "-"); dash >= 0 {
		region = zone[:dash]
	}
	for _, location := range locations {
		id := location[strings.LastIndex(location, "/")+1:]
		if id == zone || id == region || location == cluster.GetName() {
			return true
		}
	}
	return false
}
