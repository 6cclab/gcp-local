package cognito

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"sort"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

const (
	chDeviceSRP      = "DEVICE_SRP_AUTH"
	chDeviceVerifier = "DEVICE_PASSWORD_VERIFIER"
)

type deviceSettings struct {
	ChallengeRequiredOnNewDevice     bool
	DeviceOnlyRememberedOnUserPrompt bool
}

func (p *poolRecord) devices() (*deviceSettings, bool) {
	var cfg *deviceSettings
	json.Unmarshal(p.Pool.DeviceConfiguration, &cfg)
	return cfg, cfg != nil
}

type deviceMetadata struct{ DeviceKey, DeviceGroupKey string }
type device struct {
	deviceMetadata
	DeviceAttributes                                                      []attributeType
	DeviceCreateDate, DeviceLastModifiedDate, DeviceLastAuthenticatedDate protocol.Time
	Verifier, Salt                                                        string `json:",omitempty"`
	Remembered                                                            bool   `json:",omitempty"`
}
type pendingDevice struct {
	deviceMetadata
	Subject string
}
type deviceInput struct {
	AccessToken, DeviceKey, DeviceName, DeviceRememberedStatus, PaginationToken string
	Limit                                                                       int
	DeviceSecretVerifierConfig                                                  *struct{ PasswordVerifier, Salt string }
}

func (s *Service) confirmDevice(ctx context.Context, in *deviceInput) (*struct{ UserConfirmationNecessary bool }, error) {
	t, err := s.authenticate(ctx, in.AccessToken)
	if err != nil {
		return nil, err
	}
	cfg, enabled := t.p.devices()
	if !enabled {
		return nil, invalidParam("Device tracking is not enabled.")
	}
	if in.DeviceSecretVerifierConfig == nil {
		return nil, invalidParam("DeviceSecretVerifierConfig is required.")
	}
	v, err := base64.StdEncoding.DecodeString(in.DeviceSecretVerifierConfig.PasswordVerifier)
	salt, saltErr := base64.StdEncoding.DecodeString(in.DeviceSecretVerifierConfig.Salt)
	verifier := new(big.Int).SetBytes(v)
	if err != nil || saltErr != nil || len(salt) == 0 || len(salt) > 128 || verifier.Sign() <= 0 || verifier.Cmp(srpN) >= 0 {
		return nil, invalidParam("Invalid device verifier.")
	}
	pending, err := getObj[pendingDevice](ctx, t.sc.db, t.p.Pool.Id, "pending-device", in.DeviceKey)
	if err != nil {
		return nil, err
	}
	_, err = s.updateUser(ctx, t.sc, t.p, t.u.Username, func(u *user) error {
		if _, ok := u.Devices[in.DeviceKey]; ok {
			return fail("DeviceKeyExistsException", "Device already exists.")
		}
		if pending == nil || pending.Subject != u.sub() {
			return notFound("Device does not exist.")
		}
		if u.Devices == nil {
			u.Devices = map[string]device{}
		}
		now := protocol.At(s.now())
		u.Devices[in.DeviceKey] = device{deviceMetadata: pending.deviceMetadata,
			DeviceAttributes: []attributeType{{Name: "device_name", Value: in.DeviceName}},
			DeviceCreateDate: now, DeviceLastModifiedDate: now, DeviceLastAuthenticatedDate: now,
			Verifier: verifier.Text(16), Salt: new(big.Int).SetBytes(salt).Text(16), Remembered: !cfg.DeviceOnlyRememberedOnUserPrompt}
		return nil
	})
	if err == nil {
		err = delObj(ctx, t.sc.db, t.p.Pool.Id, "pending-device", in.DeviceKey)
	}
	return &struct{ UserConfirmationNecessary bool }{cfg.DeviceOnlyRememberedOnUserPrompt}, err
}

func publicDevice(d device) device {
	d.Verifier, d.Salt = "", ""
	return d
}

func (s *Service) getDevice(ctx context.Context, in *deviceInput) (*struct{ Device device }, error) {
	t, err := s.authenticate(ctx, in.AccessToken)
	if err != nil {
		return nil, err
	}
	d, ok := t.u.Devices[in.DeviceKey]
	if !ok {
		return nil, notFound("Device does not exist.")
	}
	return &struct{ Device device }{publicDevice(d)}, nil
}

func (s *Service) listDevices(ctx context.Context, in *deviceInput) (*struct {
	Devices         []device
	PaginationToken string `json:",omitempty"`
}, error) {
	t, err := s.authenticate(ctx, in.AccessToken)
	if err != nil {
		return nil, err
	}
	var all []device
	for _, d := range t.u.Devices {
		all = append(all, publicDevice(d))
	}
	sort.Slice(all, func(i, j int) bool { return all[i].DeviceKey < all[j].DeviceKey })
	page, next, err := paginate(all, in.Limit, in.PaginationToken)
	return &struct {
		Devices         []device
		PaginationToken string `json:",omitempty"`
	}{append([]device{}, page...), next}, err
}

func (s *Service) changeDevice(ctx context.Context, in *deviceInput, forget bool) (*struct{}, error) {
	t, err := s.authenticate(ctx, in.AccessToken)
	if err != nil {
		return nil, err
	}
	if !forget && in.DeviceRememberedStatus != "remembered" && in.DeviceRememberedStatus != "not_remembered" {
		return nil, invalidParam("Invalid DeviceRememberedStatus.")
	}
	_, err = s.updateUser(ctx, t.sc, t.p, t.u.Username, func(u *user) error {
		d, ok := u.Devices[in.DeviceKey]
		if !ok {
			if forget {
				return nil
			}
			return notFound("Device does not exist.")
		}
		if forget {
			delete(u.Devices, in.DeviceKey)
			return nil
		}
		d.Remembered = in.DeviceRememberedStatus == "remembered"
		d.DeviceLastModifiedDate = protocol.At(s.now())
		u.Devices[in.DeviceKey] = d
		return nil
	})
	return &struct{}{}, err
}

func (s *Service) deviceChallenge(ctx context.Context, st *authState, resp map[string]string) (*authOutput, error) {
	d, ok := st.u.Devices[st.sess.DeviceKey]
	if !ok || resp["DEVICE_KEY"] != d.DeviceKey {
		return nil, notFound("Device does not exist.")
	}
	if st.sess.Kind == chDeviceSRP {
		return s.srpChallenge(ctx, st, resp["SRP_A"], chDeviceVerifier, d.DeviceKey, d.Salt, d.Verifier)
	}
	if err := verifySRPClaim(st.sess.SRP, d.DeviceGroupKey, resp); err != nil {
		return nil, err
	}
	updated, err := s.updateUser(ctx, st.sc, st.p, st.u.Username, func(u *user) error {
		current, ok := u.Devices[d.DeviceKey]
		if !ok || current.Verifier != d.Verifier {
			return notFound("Device does not exist.")
		}
		current.DeviceLastAuthenticatedDate = protocol.At(s.now())
		u.Devices[d.DeviceKey] = current
		return nil
	})
	if err != nil {
		return nil, err
	}
	st.u = updated
	st.sess.DeviceVerified = true
	return s.nextStep(ctx, st)
}

func (s *Service) newDevice(ctx context.Context, st *authState) (*deviceMetadata, error) {
	if _, enabled := st.p.devices(); !enabled || st.sess.DeviceVerified {
		return nil, nil
	}
	region, _, _ := strings.Cut(st.p.Pool.Id, "_")
	metadata := deviceMetadata{DeviceKey: region + "_" + s.uuid(), DeviceGroupKey: s.token(12)}
	err := putObj(ctx, st.sc.db, st.p.Pool.Id, "pending-device", metadata.DeviceKey, pendingDevice{deviceMetadata: metadata, Subject: st.u.sub()})
	return &metadata, err
}

func (s *Service) registerDevices() {
	protocol.Register(s.table, "ConfirmDevice", s.confirmDevice)
	protocol.Register(s.table, "GetDevice", s.getDevice)
	protocol.Register(s.table, "ListDevices", s.listDevices)
	protocol.Register(s.table, "UpdateDeviceStatus", func(ctx context.Context, in *deviceInput) (*struct{}, error) { return s.changeDevice(ctx, in, false) })
	protocol.Register(s.table, "ForgetDevice", func(ctx context.Context, in *deviceInput) (*struct{}, error) { return s.changeDevice(ctx, in, true) })
}
