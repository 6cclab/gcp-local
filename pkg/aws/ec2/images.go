package ec2

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"slices"
	"strings"

	"golang.org/x/crypto/ssh"
)

type imageRecord struct {
	Image
	Distribution string
	Permissions  []LaunchPermission
}

func publicImages() []imageRecord {
	catalog := []struct{ id, name, owner, alias, distribution, parameter string }{
		{"ami-00000000000000001", "al2023-ami-2023.10.20260202.0-kernel-6.1-x86_64", "137112412989", "amazon", "amazonlinux:2023", "/aws/service/ami-amazon-linux-latest/al2023-ami-kernel-default-x86_64"},
		{"ami-00000000000000002", "ubuntu/images/hvm-ssd/ubuntu-jammy-22.04-amd64-server-20260202", "099720109477", "", "ubuntu:22.04", "/aws/service/canonical/ubuntu/server/22.04/stable/current/amd64/hvm/ebs-gp2/ami-id"},
		{"ami-00000000000000003", "ubuntu/images/hvm-ssd-gp3/ubuntu-noble-24.04-amd64-server-20260202", "099720109477", "", "ubuntu:24.04", "/aws/service/canonical/ubuntu/server/24.04/stable/current/amd64/hvm/ebs-gp3/ami-id"},
		{"ami-00000000000000004", "debian-12-amd64-20260202", "136693071363", "", "debian:12", "/aws/service/debian/release/12/latest/amd64"},
		{"ami-00000000000000005", "al2023-ami-2023.10.20260202.0-kernel-6.1-arm64", "137112412989", "amazon", "amazonlinux:2023", "/aws/service/ami-amazon-linux-latest/al2023-ami-kernel-default-arm64"},
		{"ami-00000000000000006", "ubuntu/images/hvm-ssd-gp3/ubuntu-noble-24.04-arm64-server-20260202", "099720109477", "", "ubuntu:24.04", "/aws/service/canonical/ubuntu/server/24.04/stable/current/arm64/hvm/ebs-gp3/ami-id"},
	}
	var out []imageRecord
	for _, row := range catalog {
		arch := "x86_64"
		if strings.Contains(row.name, "arm64") {
			arch = "arm64"
		}
		im := Image{ImageId: row.id, ImageLocation: row.owner + "/" + row.name, Name: row.name, OwnerId: row.owner, ImageOwnerAlias: row.alias, Public: ptr(true),
			CreationDate: "2026-02-02T00:00:00.000Z", State: "available", Architecture: arch, ImageType: "machine", RootDeviceType: "ebs", RootDeviceName: "/dev/xvda",
			VirtualizationType: "hvm", Hypervisor: "xen", EnaSupport: ptr(true), PlatformDetails: "Linux/UNIX", UsageOperation: "RunInstances", PublicSsmParameterName: row.parameter,
			BlockDeviceMappings: []BlockDeviceMapping{{DeviceName: "/dev/xvda", Ebs: &EbsBlockDevice{VolumeSize: ptr(8), VolumeType: "gp3", DeleteOnTermination: ptr(true)}}}}
		out = append(out, imageRecord{Image: im, Distribution: row.distribution})
	}
	return out
}

// PublicParameter resolves a local public AMI's SSM parameter name.
func PublicParameter(name string) (string, bool) {
	for _, im := range publicImages() {
		if im.PublicSsmParameterName == name {
			return im.ImageId, true
		}
	}
	return "", false
}

func lookupImage(r request, name string) (imageRecord, error) {
	for _, im := range publicImages() {
		if name == im.ImageId || name == im.Name || strings.TrimPrefix(name, "resolve:ssm:") == im.PublicSsmParameterName {
			return im, nil
		}
	}
	return get[imageRecord](r, images, name)
}

func (s *Service) registerImages() {
	register(s, "DescribeImages", func(r request, in *DescribeImagesRequest) (*DescribeImagesResult, error) {
		pool := publicImages()
		if len(in.ImageIds) > 0 {
			pool = nil
			for _, id := range in.ImageIds {
				im, err := lookupImage(r, id)
				if err != nil {
					return nil, err
				}
				pool = append(pool, im)
			}
		} else {
			items, err := records[imageRecord](r, images)
			if err != nil {
				return nil, err
			}
			for _, im := range items {
				pool = append(pool, im.data)
			}
		}
		out := &DescribeImagesResult{Images: []Image{}}
		for _, im := range pool {
			if len(in.Owners) > 0 && !slices.ContainsFunc(in.Owners, func(owner string) bool {
				return owner == im.OwnerId || owner == im.ImageOwnerAlias || owner == "self" && im.OwnerId == r.account
			}) {
				continue
			}
			if len(in.ExecutableUsers) > 0 && !slices.ContainsFunc(in.ExecutableUsers, func(user string) bool {
				return user == "all" && val(im.Public) || user == "self" && (im.OwnerId == r.account || val(im.Public)) || slices.ContainsFunc(im.Permissions, func(p LaunchPermission) bool { return p.UserId == user })
			}) {
				continue
			}
			if matches(in.Filters, im.Tags, fields{"name": {im.Name}, "image-id": {im.ImageId}, "state": {im.State}, "owner-id": {im.OwnerId},
				"owner-alias": {im.ImageOwnerAlias}, "architecture": {im.Architecture}, "root-device-type": {im.RootDeviceType}, "virtualization-type": {im.VirtualizationType},
				"is-public": {fmt.Sprint(val(im.Public))}, "image-type": {im.ImageType}, "platform-details": {im.PlatformDetails}}) {
				out.Images = append(out.Images, im.Image)
			}
		}
		return out, nil
	})
	register(s, "RegisterImage", func(r request, in *RegisterImageRequest) (*RegisterImageResult, error) {
		im, err := project[Image](in)
		if err != nil {
			return nil, err
		}
		return storeImage(r, im, "debian:12", tagged(in.TagSpecifications, "image"))
	})
	register(s, "CreateImage", func(r request, in *CreateImageRequest) (*CreateImageResult, error) {
		v, err := get[instanceRecord](r, instances, in.InstanceId)
		if err != nil {
			return nil, err
		}
		im := Image{Name: in.Name, Description: in.Description, SourceInstanceId: v.InstanceId, RootDeviceName: v.RootDeviceName, Architecture: v.Architecture, BlockDeviceMappings: in.BlockDeviceMappings}
		if len(im.BlockDeviceMappings) == 0 {
			for _, mapping := range v.BlockDeviceMappings {
				volume, err := get[Volume](r, volumes, mapping.Ebs.VolumeId)
				if err != nil {
					return nil, err
				}
				snap := newSnapshot(r, volume, "Created by CreateImage", tagged(in.TagSpecifications, "snapshot"))
				if err := put(r, snapshots, snap.SnapshotId, snap); err != nil {
					return nil, err
				}
				im.BlockDeviceMappings = append(im.BlockDeviceMappings, BlockDeviceMapping{DeviceName: mapping.DeviceName, Ebs: &EbsBlockDevice{
					SnapshotId: snap.SnapshotId, VolumeSize: volume.Size, VolumeType: volume.VolumeType, DeleteOnTermination: mapping.Ebs.DeleteOnTermination,
				}})
			}
		}
		got, err := storeImage(r, im, v.Distribution, tagged(in.TagSpecifications, "image"))
		if err != nil {
			return nil, err
		}
		return &CreateImageResult{ImageId: got.ImageId}, nil
	})
	register(s, "DeregisterImage", func(r request, in *DeregisterImageRequest) (*DeregisterImageResult, error) {
		if _, err := get[imageRecord](r, images, in.ImageId); err != nil {
			return nil, err
		}
		return &DeregisterImageResult{Return: ptr(true)}, erase(r, images, in.ImageId)
	})
	register(s, "DescribeImageAttribute", func(r request, in *DescribeImageAttributeRequest) (*ImageAttribute, error) {
		im, err := lookupImage(r, in.ImageId)
		if err != nil {
			return nil, err
		}
		out := &ImageAttribute{ImageId: im.ImageId}
		switch in.Attribute {
		case "launchPermission":
			out.LaunchPermissions = im.Permissions
			if val(im.Public) {
				out.LaunchPermissions = append(out.LaunchPermissions, LaunchPermission{Group: "all"})
			}
		case "description":
			out.Description = &AttributeValue{Value: im.Description}
		case "blockDeviceMapping":
			out.BlockDeviceMappings = im.BlockDeviceMappings
		case "imdsSupport":
			out.ImdsSupport = &AttributeValue{Value: im.ImdsSupport}
		default:
			return nil, invalid("Invalid image attribute: %s", in.Attribute)
		}
		return out, nil
	})
	register(s, "ModifyImageAttribute", func(r request, in *ModifyImageAttributeRequest) (*success, error) {
		im, err := get[imageRecord](r, images, in.ImageId)
		if err != nil {
			return nil, err
		}
		if in.Description != nil {
			im.Description = in.Description.Value
		}
		if in.ImdsSupport != nil {
			im.ImdsSupport = in.ImdsSupport.Value
		}
		if in.LaunchPermission != nil {
			for _, p := range in.LaunchPermission.Add {
				if p.Group == "all" {
					im.Public = ptr(true)
				} else {
					im.Permissions = append(im.Permissions, p)
				}
			}
			for _, p := range in.LaunchPermission.Remove {
				if p.Group == "all" {
					im.Public = ptr(false)
				} else {
					im.Permissions = slices.DeleteFunc(im.Permissions, func(x LaunchPermission) bool { return x == p })
				}
			}
		}
		return done(put(r, images, im.ImageId, im))
	})
}

func storeImage(r request, im Image, distribution string, tags []Tag) (*RegisterImageResult, error) {
	if len(im.Name) < 3 || len(im.Name) > 128 {
		return nil, invalid("AMI name must be between 3 and 128 characters.")
	}
	items, err := records[imageRecord](r, images)
	if err != nil {
		return nil, err
	}
	for _, x := range items {
		if x.data.Name == im.Name {
			return nil, fault("InvalidAMIName.Duplicate", "AMI name %s is already in use.", im.Name)
		}
	}
	im.ImageId = id("ami")
	im.ImageLocation = fallback(im.ImageLocation, r.account+"/"+im.Name)
	im.OwnerId, im.State, im.ImageType, im.RootDeviceType = r.account, "available", "machine", "ebs"
	im.CreationDate = stamp(r.s.now()).ISO()
	im.Public, im.Tags = ptr(false), tags
	im.Architecture = fallback(im.Architecture, "x86_64")
	im.VirtualizationType = fallback(im.VirtualizationType, "hvm")
	im.RootDeviceName = fallback(im.RootDeviceName, "/dev/xvda")
	return &RegisterImageResult{ImageId: im.ImageId}, put(r, images, im.ImageId, imageRecord{Image: im, Distribution: distribution})
}

type keyRecord struct{ KeyPairInfo }

func lookupKey(r request, name string) (keyRecord, error) {
	items, err := records[keyRecord](r, keyPairs)
	if err != nil {
		return keyRecord{}, err
	}
	for _, k := range items {
		if k.data.KeyName == name {
			return k.data, nil
		}
	}
	return keyRecord{}, keyPairs.notFound(name)
}

func saveKey(r request, name, public string, key ssh.PublicKey, tags []Tag) (keyRecord, error) {
	if name == "" || len(name) > 255 {
		return keyRecord{}, invalid("Invalid key pair name.")
	}
	if _, err := lookupKey(r, name); err == nil {
		return keyRecord{}, fault("InvalidKeyPair.Duplicate", "The keypair '%s' already exists.", name)
	} else if !isCode(err, keyPairs.missing) {
		return keyRecord{}, err
	}
	typ := "rsa"
	fingerprint := ssh.FingerprintLegacyMD5(key)
	if key.Type() == ssh.KeyAlgoED25519 {
		typ = "ed25519"
		fingerprint = ssh.FingerprintSHA256(key)
	}
	k := keyRecord{KeyPairInfo: KeyPairInfo{KeyPairId: id("key"), KeyName: name, KeyFingerprint: fingerprint,
		KeyType: typ, PublicKey: public, CreateTime: stamp(r.s.now()), Tags: tags}}
	return k, put(r, keyPairs, k.KeyPairId, k)
}

func (s *Service) registerKeys() {
	register(s, "CreateKeyPair", func(r request, in *CreateKeyPairRequest) (*KeyPair, error) {
		if in.KeyFormat != "" && in.KeyFormat != "pem" {
			return nil, invalid("Unsupported key format: %s", in.KeyFormat)
		}
		var public ssh.PublicKey
		var private *pem.Block
		switch in.KeyType {
		case "", "rsa":
			key, err := rsa.GenerateKey(rand.Reader, 2048)
			if err != nil {
				return nil, err
			}
			public, err = ssh.NewPublicKey(&key.PublicKey)
			if err != nil {
				return nil, err
			}
			private = &pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}
		case "ed25519":
			pub, key, err := ed25519.GenerateKey(rand.Reader)
			if err != nil {
				return nil, err
			}
			public, err = ssh.NewPublicKey(pub)
			if err != nil {
				return nil, err
			}
			private, err = ssh.MarshalPrivateKey(key, in.KeyName)
			if err != nil {
				return nil, err
			}
		default:
			return nil, invalid("Unsupported key type: %s", in.KeyType)
		}
		k, err := saveKey(r, in.KeyName, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(public))), public, tagged(in.TagSpecifications, "key-pair"))
		if err != nil {
			return nil, err
		}
		return &KeyPair{KeyName: k.KeyName, KeyPairId: k.KeyPairId, KeyFingerprint: k.KeyFingerprint, Tags: k.Tags,
			KeyMaterial: string(pem.EncodeToMemory(private))}, nil
	})
	register(s, "ImportKeyPair", func(r request, in *ImportKeyPairRequest) (*ImportKeyPairResult, error) {
		pub, _, _, _, err := ssh.ParseAuthorizedKey(in.PublicKeyMaterial)
		if err != nil {
			pub, err = ssh.ParsePublicKey(in.PublicKeyMaterial)
		}
		if err != nil || (pub.Type() != ssh.KeyAlgoRSA && pub.Type() != ssh.KeyAlgoED25519) {
			return nil, fault("InvalidKey.Format", "Key is not in a valid OpenSSH RSA or ED25519 public key format.")
		}
		k, err := saveKey(r, in.KeyName, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub))), pub, tagged(in.TagSpecifications, "key-pair"))
		return &ImportKeyPairResult{KeyName: k.KeyName, KeyPairId: k.KeyPairId, KeyFingerprint: k.KeyFingerprint, Tags: k.Tags}, err
	})
	register(s, "DescribeKeyPairs", func(r request, in *DescribeKeyPairsRequest) (*DescribeKeyPairsResult, error) {
		for _, name := range in.KeyNames {
			if _, err := lookupKey(r, name); err != nil {
				return nil, err
			}
		}
		items, err := selectRecords(r, keyPairs, in.KeyPairIds, func(k keyRecord) bool {
			return (len(in.KeyNames) == 0 || slices.Contains(in.KeyNames, k.KeyName)) && matches(in.Filters, k.Tags, fields{"key-pair-id": {k.KeyPairId}, "key-name": {k.KeyName}, "fingerprint": {k.KeyFingerprint}})
		})
		out := &DescribeKeyPairsResult{KeyPairs: []KeyPairInfo{}}
		for _, k := range items {
			if !val(in.IncludePublicKey) {
				k.PublicKey = ""
			}
			out.KeyPairs = append(out.KeyPairs, k.KeyPairInfo)
		}
		return out, err
	})
	register(s, "DeleteKeyPair", func(r request, in *DeleteKeyPairRequest) (*DeleteKeyPairResult, error) {
		id := in.KeyPairId
		if id == "" {
			k, err := lookupKey(r, in.KeyName)
			if err != nil {
				if isCode(err, keyPairs.missing) {
					return &DeleteKeyPairResult{Return: ptr(true)}, nil
				}
				return nil, err
			}
			id = k.KeyPairId
		}
		return &DeleteKeyPairResult{Return: ptr(true), KeyPairId: id}, erase(r, keyPairs, id)
	})
}
