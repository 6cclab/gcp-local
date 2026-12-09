package logging

import (
	"context"
	"strings"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/gcp/rest"
)

const kindSettings = "settings"

func (s *Service) settingsLocked(key string) (*loggingpb.Settings, error) {
	name := scopeName(key) + "/settings"
	settings := &loggingpb.Settings{}
	ok, err := s.getLocked(key, kindSettings, name, settings)
	if !ok && err == nil {
		settings.Name = name
		settings.KmsServiceAccountId = strings.TrimPrefix(writerIdentity(key, destination{}), "serviceAccount:")
	}
	return settings, err
}

func (s *Service) GetSettings(_ context.Context, r *loggingpb.GetSettingsRequest) (*loggingpb.Settings, error) {
	key, err := parseScope(strings.TrimSuffix(r.Name, "/settings"))
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.settingsLocked(key)
}

func (s *Service) UpdateSettings(_ context.Context, r *loggingpb.UpdateSettingsRequest) (*loggingpb.Settings, error) {
	key, err := parseScope(strings.TrimSuffix(r.Name, "/settings"))
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	settings, err := s.settingsLocked(key)
	if err != nil {
		return nil, err
	}
	mask := r.GetUpdateMask().GetPaths()
	if len(mask) == 0 {
		mask = []string{"kms_key_name", "storage_location", "disable_default_sink", "default_sink_config"}
	}
	mask, defaultSink := takeDefaultSinkMask(mask)
	if len(mask) > 0 {
		if err := rest.ApplyMask(settings, r.Settings, mask, "name", "kms_service_account_id"); err != nil {
			return nil, err
		}
	}
	if defaultSink {
		raw := getDefaultSinkConfig(r.Settings)
		if err := s.applyDefaultSinkConfig(&loggingpb.LogSink{Filter: defaultFilter}, raw); err != nil {
			return nil, err
		}
		putDefaultSinkConfig(settings, raw)
	}
	if settings.StorageLocation != "" && !locationPattern.MatchString(settings.StorageLocation) {
		return nil, status.Error(codes.InvalidArgument, "Invalid storage location.")
	}
	return settings, s.saveSettingsLocked(key, settings)
}

func cmekSettings(settings *loggingpb.Settings) *loggingpb.CmekSettings {
	return &loggingpb.CmekSettings{
		Name:             strings.TrimSuffix(settings.Name, "/settings") + "/cmekSettings",
		KmsKeyName:       settings.KmsKeyName,
		ServiceAccountId: settings.KmsServiceAccountId,
	}
}

func (s *Service) GetCmekSettings(_ context.Context, r *loggingpb.GetCmekSettingsRequest) (*loggingpb.CmekSettings, error) {
	settings, err := s.GetSettings(context.Background(), &loggingpb.GetSettingsRequest{Name: strings.TrimSuffix(r.Name, "/cmekSettings")})
	if err != nil {
		return nil, err
	}
	return cmekSettings(settings), nil
}

func (s *Service) UpdateCmekSettings(_ context.Context, r *loggingpb.UpdateCmekSettingsRequest) (*loggingpb.CmekSettings, error) {
	key, err := parseScope(strings.TrimSuffix(r.Name, "/cmekSettings"))
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	settings, err := s.settingsLocked(key)
	if err != nil {
		return nil, err
	}
	cmek := cmekSettings(settings)
	mask := r.GetUpdateMask().GetPaths()
	if len(mask) == 0 {
		mask = []string{"kms_key_name"}
	}
	if err := rest.ApplyMask(cmek, r.CmekSettings, mask, "name", "service_account_id", "kms_key_version_name"); err != nil {
		return nil, err
	}
	settings.KmsKeyName = cmek.KmsKeyName
	return cmek, s.saveSettingsLocked(key, settings)
}

func (s *Service) saveSettingsLocked(key string, settings *loggingpb.Settings) error {
	if err := s.checkKey(settings.KmsKeyName); err != nil {
		return err
	}
	return s.putLocked(key, kindSettings, settings.Name, settings)
}
