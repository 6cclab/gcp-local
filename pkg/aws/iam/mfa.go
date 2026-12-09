package iam

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base32"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// Virtual MFA devices are time-based one-time password (RFC 6238) devices.
// A code is checked against the service clock, within one 30-second step
// either way; a device that has drifted further is realigned by
// ResyncMFADevice. A code works once.

const (
	mfaDevicesPerUser = 8
	// A resync accepts a device clock up to ten minutes off.
	resyncWindow = 20
)

// VirtualMFADevice is IAM's VirtualMFADevice shape.
type VirtualMFADevice struct {
	SerialNumber     string         `json:"SerialNumber"`
	Base32StringSeed []byte         `json:"Base32StringSeed,omitempty"` // base32 text, which the wire base64-encodes
	QRCodePNG        []byte         `json:"QRCodePNG,omitempty"`
	User             *User          `json:"User,omitempty"`
	EnableDate       *protocol.Time `json:"EnableDate,omitempty"`
	Tags             []Tag          `json:"Tags,omitempty"`
}

// MFADevice is IAM's MFADevice shape.
type MFADevice struct {
	UserName     string        `json:"UserName"`
	SerialNumber string        `json:"SerialNumber"`
	EnableDate   protocol.Time `json:"EnableDate"`
}

type mfaRec struct {
	Serial   string         `json:"serial"`
	Seed     string         `json:"seed"` // base32
	User     string         `json:"user,omitempty"`
	Enabled  *protocol.Time `json:"enabled,omitempty"`
	Tags     []Tag          `json:"tags,omitempty"`
	Offset   int64          `json:"offset,omitempty"`    // steps the device clock is ahead
	LastStep int64          `json:"last_step,omitempty"` // the newest step a code was accepted for
}

func (r mfaRec) key() ([]byte, error) {
	return base32.StdEncoding.DecodeString(r.Seed)
}

func (r mfaRec) at(now time.Time) time.Time {
	return now.Add(time.Duration(r.Offset*awslocal.TOTPStep) * time.Second)
}

type createVirtualMFADeviceIn struct {
	VirtualMFADeviceName string `json:"VirtualMFADeviceName"`
	Path                 string `json:"Path"`
	Tags                 []Tag  `json:"Tags"`
}

type virtualMFADeviceOut struct {
	VirtualMFADevice VirtualMFADevice `json:"VirtualMFADevice"`
}

type serialIn struct {
	SerialNumber string `json:"SerialNumber"`
}

type enableMFADeviceIn struct {
	UserName            string `json:"UserName"`
	SerialNumber        string `json:"SerialNumber"`
	AuthenticationCode1 string `json:"AuthenticationCode1"`
	AuthenticationCode2 string `json:"AuthenticationCode2"`
}

type deactivateMFADeviceIn struct {
	UserName     string `json:"UserName"`
	SerialNumber string `json:"SerialNumber"`
}

type listMFADevicesIn struct {
	UserName string `json:"UserName"`
	pageIn
}

type listMFADevicesOut struct {
	MFADevices []MFADevice `json:"MFADevices"`
	pageOut
}

type tagMFADeviceIn struct {
	SerialNumber string `json:"SerialNumber"`
	Tags         []Tag  `json:"Tags"`
}

type untagMFADeviceIn struct {
	SerialNumber string   `json:"SerialNumber"`
	TagKeys      []string `json:"TagKeys"`
}

type listMFADeviceTagsIn struct {
	SerialNumber string `json:"SerialNumber"`
	pageIn
}

type listVirtualMFADevicesIn struct {
	AssignmentStatus string `json:"AssignmentStatus"`
	pageIn
}

type listVirtualMFADevicesOut struct {
	VirtualMFADevices []VirtualMFADevice `json:"VirtualMFADevices"`
	pageOut
}

func noSuchDevice(serial string) error {
	return protocol.NotFound("NoSuchEntity", "VirtualMFADevice with serial number %s doesn't exist.", serial)
}

func invalidCode() error {
	return protocol.Errorf(http.StatusForbidden, "InvalidAuthenticationCode", "Authentication code for device is not valid.")
}

func (s *Service) registerMFA() {
	t := s.table
	protocol.Register(t, "CreateVirtualMFADevice", func(ctx context.Context, in *createVirtualMFADeviceIn) (*virtualMFADeviceOut, error) {
		if err := checkName("VirtualMFADeviceName", in.VirtualMFADeviceName, 226); err != nil {
			return nil, err
		}
		path, err := checkPath(in.Path)
		if err != nil {
			return nil, err
		}
		tags, err := addTags(nil, in.Tags)
		if err != nil {
			return nil, err
		}
		seed := make([]byte, 20)
		if _, err := rand.Read(seed); err != nil {
			return nil, err
		}
		var rec mfaRec
		err = s.tx(ctx, func(tx *sql.Tx, c protocol.Caller) error {
			rec = mfaRec{Serial: arn(c.Account, "mfa", path, in.VirtualMFADeviceName),
				Seed: base32.StdEncoding.EncodeToString(seed), Tags: tags}
			if exists(ctx, tx, kindMFA, rec.Serial) {
				return protocol.Conflict("EntityAlreadyExists", "MFADevice entity at the same path and name already exists.")
			}
			return put(ctx, tx, kindMFA, rec.Serial, &rec)
		})
		return &virtualMFADeviceOut{VirtualMFADevice: VirtualMFADevice{SerialNumber: rec.Serial, Base32StringSeed: []byte(rec.Seed), Tags: tags}}, err
	})
	protocol.Register(t, "DeleteVirtualMFADevice", func(ctx context.Context, in *serialIn) (*struct{}, error) {
		return nil, s.tx(ctx, func(tx *sql.Tx, _ protocol.Caller) error {
			var rec mfaRec
			if err := getIn(ctx, tx, kindMFA, in.SerialNumber, &rec); err != nil {
				return noSuchDevice(in.SerialNumber)
			}
			if rec.User != "" {
				return deleteConflict("Cannot delete entity, must deactivate MFA device first.")
			}
			return remove(ctx, tx, kindMFA, in.SerialNumber)
		})
	})
	protocol.Register(t, "TagMFADevice", func(ctx context.Context, in *tagMFADeviceIn) (*struct{}, error) {
		return nil, update(s, ctx, kindMFA, in.SerialNumber, func(d *mfaRec, _ *sql.Tx, _ protocol.Caller) (err error) {
			d.Tags, err = addTags(d.Tags, in.Tags)
			return err
		})
	})
	protocol.Register(t, "UntagMFADevice", func(ctx context.Context, in *untagMFADeviceIn) (*struct{}, error) {
		return nil, update(s, ctx, kindMFA, in.SerialNumber, func(d *mfaRec, _ *sql.Tx, _ protocol.Caller) error {
			d.Tags = removeTags(d.Tags, in.TagKeys)
			return nil
		})
	})
	protocol.Register(t, "ListMFADeviceTags", func(ctx context.Context, in *listMFADeviceTagsIn) (*listTagsOut, error) {
		d, _, err := read[mfaRec](s, ctx, kindMFA, in.SerialNumber)
		if err != nil {
			return nil, noSuchDevice(in.SerialNumber)
		}
		items, po, err := page(d.Tags, in.pageIn)
		return &listTagsOut{Tags: items, pageOut: po}, err
	})
	protocol.Register(t, "ListVirtualMFADevices", func(ctx context.Context, in *listVirtualMFADevicesIn) (*listVirtualMFADevicesOut, error) {
		switch in.AssignmentStatus {
		case "", "Any", "Assigned", "Unassigned":
		default:
			return nil, protocol.Invalid("AssignmentStatus must be Assigned, Unassigned or Any.")
		}
		recs, _, err := list[mfaRec](s, ctx, kindMFA)
		if err != nil {
			return nil, err
		}
		devices := []VirtualMFADevice{}
		for _, r := range recs {
			if in.AssignmentStatus == "Assigned" && r.User == "" || in.AssignmentStatus == "Unassigned" && r.User != "" {
				continue
			}
			device := VirtualMFADevice{SerialNumber: r.Serial, Tags: r.Tags}
			if r.User != "" {
				user, _, err := read[userRec](s, ctx, kindUser, r.User)
				if err != nil {
					return nil, err
				}
				u := user.User
				u.Tags = nil
				device.User, device.EnableDate = &u, r.Enabled
			}
			devices = append(devices, device)
		}
		items, po, err := page(devices, in.pageIn)
		return &listVirtualMFADevicesOut{VirtualMFADevices: items, pageOut: po}, err
	})
	protocol.Register(t, "EnableMFADevice", func(ctx context.Context, in *enableMFADeviceIn) (*struct{}, error) {
		return nil, s.changeMFA(ctx, in.UserName, in.SerialNumber, func(user *userRec, dev *mfaRec) error {
			if dev.User != "" {
				return protocol.Conflict("EntityAlreadyExists", "MFA device %s is already enabled.", in.SerialNumber)
			}
			if len(user.MFA) >= mfaDevicesPerUser {
				return protocol.Conflict("LimitExceeded", "Cannot exceed quota for MFADevicesPerUser: %d", mfaDevicesPerUser)
			}
			key, err := dev.key()
			if err != nil {
				return err
			}
			step, ok := awslocal.CheckTOTPPair(key, in.AuthenticationCode1, in.AuthenticationCode2, s.now(), 1)
			if !ok {
				return invalidCode()
			}
			enabled := s.stamp()
			dev.User, dev.Enabled, dev.LastStep = user.User.UserName, &enabled, step
			user.MFA = append(user.MFA, dev.Serial)
			return nil
		})
	})
	protocol.Register(t, "ResyncMFADevice", func(ctx context.Context, in *enableMFADeviceIn) (*struct{}, error) {
		return nil, s.changeMFA(ctx, in.UserName, in.SerialNumber, func(user *userRec, dev *mfaRec) error {
			if !strings.EqualFold(dev.User, user.User.UserName) {
				return noSuchDevice(in.SerialNumber)
			}
			key, err := dev.key()
			if err != nil {
				return err
			}
			step, ok := awslocal.CheckTOTPPair(key, in.AuthenticationCode1, in.AuthenticationCode2, s.now(), resyncWindow)
			if !ok {
				return invalidCode()
			}
			dev.Offset = step - awslocal.TOTPCounter(s.now())
			dev.LastStep = step
			return nil
		})
	})
	protocol.Register(t, "DeactivateMFADevice", func(ctx context.Context, in *deactivateMFADeviceIn) (*struct{}, error) {
		return nil, s.changeMFA(ctx, in.UserName, in.SerialNumber, func(user *userRec, dev *mfaRec) error {
			if !strings.EqualFold(dev.User, user.User.UserName) {
				return protocol.NotFound("NoSuchEntity", "MFA device %s isn't enabled for user %s.", in.SerialNumber, in.UserName)
			}
			dev.User, dev.Enabled, dev.Offset, dev.LastStep = "", nil, 0, 0
			user.MFA = slices.DeleteFunc(user.MFA, func(serial string) bool { return serial == dev.Serial })
			return nil
		})
	})
	protocol.Register(t, "ListMFADevices", func(ctx context.Context, in *listMFADevicesIn) (*listMFADevicesOut, error) {
		name := in.UserName
		if name == "" {
			c := protocol.CallerFrom(ctx)
			if !strings.Contains(c.Arn, ":user/") {
				return nil, protocol.Invalid("UserName is required for a caller that isn't an IAM user.")
			}
			name = c.Arn[strings.LastIndex(c.Arn, "/")+1:]
		}
		user, _, err := read[userRec](s, ctx, kindUser, name)
		if err != nil {
			return nil, err
		}
		devices := []MFADevice{}
		for _, serial := range user.MFA {
			dev, _, err := read[mfaRec](s, ctx, kindMFA, serial)
			if err != nil {
				return nil, err
			}
			device := MFADevice{UserName: user.User.UserName, SerialNumber: serial}
			if dev.Enabled != nil {
				device.EnableDate = *dev.Enabled
			}
			devices = append(devices, device)
		}
		items, po, err := page(devices, in.pageIn)
		return &listMFADevicesOut{MFADevices: items, pageOut: po}, err
	})
}

// changeMFA lets f change a user and one of the account's devices together.
func (s *Service) changeMFA(ctx context.Context, userName, serial string, f func(*userRec, *mfaRec) error) error {
	return s.tx(ctx, func(tx *sql.Tx, _ protocol.Caller) error {
		var user userRec
		if err := getIn(ctx, tx, kindUser, userName, &user); err != nil {
			return err
		}
		var dev mfaRec
		if err := getIn(ctx, tx, kindMFA, serial, &dev); err != nil {
			return noSuchDevice(serial)
		}
		if err := f(&user, &dev); err != nil {
			return err
		}
		if err := put(ctx, tx, kindUser, userName, &user); err != nil {
			return err
		}
		return put(ctx, tx, kindMFA, serial, &dev)
	})
}

// VerifyMFA checks a code from the virtual MFA device serial, which must be
// enabled for user, and uses the code up. STS calls it for GetSessionToken
// and AssumeRole.
func (s *Service) VerifyMFA(ctx context.Context, user, serial, code string) error {
	unknown := protocol.Errorf(http.StatusForbidden, "AccessDenied", "MultiFactorAuthentication failed, unable to validate MFA code.  Please verify your MFA serial number is valid and associated with this user.")
	parsed, err := awslocal.ParseARN(serial)
	if err != nil || parsed.Service != "iam" || !strings.HasPrefix(parsed.Resource, "mfa/") {
		return unknown
	}
	db, err := s.dbs.For(parsed.Account)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var dev mfaRec
	if err := getIn(ctx, tx, kindMFA, serial, &dev); err != nil || user == "" || !strings.EqualFold(dev.User, user) {
		return unknown
	}
	key, err := dev.key()
	if err != nil {
		return err
	}
	step, ok := awslocal.CheckTOTP(key, code, dev.at(s.now()), 1)
	if !ok || step <= dev.LastStep {
		return protocol.Errorf(http.StatusForbidden, "AccessDenied", "MultiFactorAuthentication failed with invalid MFA one time pass code. ")
	}
	dev.LastStep = step
	if err := put(ctx, tx, kindMFA, serial, &dev); err != nil {
		return err
	}
	return tx.Commit()
}
