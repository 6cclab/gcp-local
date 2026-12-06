package ec2

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
)

var templates = resource{"launch-template", "InvalidLaunchTemplateId.NotFound"}

type templateRecord struct {
	LaunchTemplate
	Versions []LaunchTemplateVersion
	Serial   int64
}

func lookupTemplate(r request, id, name string) (templateRecord, error) {
	if id != "" {
		return get[templateRecord](r, templates, id)
	}
	all, err := records[templateRecord](r, templates)
	if err != nil {
		return templateRecord{}, err
	}
	for _, t := range all {
		if t.data.LaunchTemplateName == name {
			return t.data, nil
		}
	}
	return templateRecord{}, fault("InvalidLaunchTemplateName.NotFoundException", "The specified launch template '%s' does not exist.", name)
}

func versionNumber(t templateRecord, v string) (int64, error) {
	switch v {
	case "", "$Default":
		return val(t.DefaultVersionNumber), nil
	case "$Latest":
		return val(t.LatestVersionNumber), nil
	default:
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 1 {
			return 0, invalid("Invalid launch template version: %s", v)
		}
		return n, nil
	}
}
func lookupVersion(t templateRecord, v string) (LaunchTemplateVersion, error) {
	n, err := versionNumber(t, v)
	if err != nil {
		return LaunchTemplateVersion{}, err
	}
	for _, x := range t.Versions {
		if val(x.VersionNumber) == n {
			x.DefaultVersion = ptr(n == val(t.DefaultVersionNumber))
			return x, nil
		}
	}
	return LaunchTemplateVersion{}, fault("InvalidLaunchTemplateId.VersionNotFound", "Launch template version %d does not exist.", n)
}
func overlay[T any](base, update any) (T, error) {
	a, err := project[map[string]json.RawMessage](base)
	if err != nil {
		var zero T
		return zero, err
	}
	b, err := project[map[string]json.RawMessage](update)
	if err != nil {
		var zero T
		return zero, err
	}
	if a == nil {
		a = map[string]json.RawMessage{}
	}
	maps.Copy(a, b)
	return project[T](a)
}
func applyLaunchTemplate(r request, in *RunInstancesRequest) error {
	p := in.LaunchTemplate
	t, err := lookupTemplate(r, p.LaunchTemplateId, p.LaunchTemplateName)
	if err != nil {
		return err
	}
	v, err := lookupVersion(t, p.Version)
	if err != nil {
		return err
	}
	out, err := overlay[RunInstancesRequest](v.LaunchTemplateData, in)
	if err == nil {
		if _, managed := r.ctx.Value(scalingLaunchKey{}).(scalingLaunch); managed {
			out.LaunchTemplate = &LaunchTemplateSpecification{LaunchTemplateId: t.LaunchTemplateId, LaunchTemplateName: t.LaunchTemplateName, Version: fmt.Sprint(val(v.VersionNumber))}
		}
		*in = out
	}
	return err
}

func (s *Service) registerLaunchTemplates() {
	register(s, "CreateLaunchTemplate", func(r request, in *CreateLaunchTemplateRequest) (*CreateLaunchTemplateResult, error) {
		if len(in.LaunchTemplateName) < 3 || in.LaunchTemplateData == nil {
			return nil, invalid("A launch template needs a name and launch template data.")
		}
		if _, err := lookupTemplate(r, "", in.LaunchTemplateName); err == nil {
			return nil, fault("InvalidLaunchTemplateName.AlreadyExistsException", "The launch template '%s' already exists.", in.LaunchTemplateName)
		} else if !isCode(err, "InvalidLaunchTemplateName.NotFoundException") {
			return nil, err
		}
		t := templateRecord{LaunchTemplate: LaunchTemplate{LaunchTemplateId: id("lt"), LaunchTemplateName: in.LaunchTemplateName, CreateTime: stamp(r.s.now()), CreatedBy: "arn:aws:iam::" + r.account + ":root", DefaultVersionNumber: ptr(int64(1)), Tags: tagged(in.TagSpecifications, "launch-template")}}
		data, err := project[ResponseLaunchTemplateData](in.LaunchTemplateData)
		if err != nil {
			return nil, err
		}
		addVersion(r, &t, in.VersionDescription, data)
		return &CreateLaunchTemplateResult{LaunchTemplate: &t.LaunchTemplate}, put(r, templates, t.LaunchTemplateId, t)
	})
	register(s, "DescribeLaunchTemplates", func(r request, in *DescribeLaunchTemplatesRequest) (*DescribeLaunchTemplatesResult, error) {
		for _, name := range in.LaunchTemplateNames {
			if _, err := lookupTemplate(r, "", name); err != nil {
				return nil, err
			}
		}
		items, err := selectRecords(r, templates, in.LaunchTemplateIds, func(t templateRecord) bool {
			return (len(in.LaunchTemplateNames) == 0 || slices.Contains(in.LaunchTemplateNames, t.LaunchTemplateName)) && matches(in.Filters, t.Tags, fields{"launch-template-id": {t.LaunchTemplateId}, "launch-template-name": {t.LaunchTemplateName}})
		})
		out := &DescribeLaunchTemplatesResult{LaunchTemplates: []LaunchTemplate{}}
		for _, t := range items {
			out.LaunchTemplates = append(out.LaunchTemplates, t.LaunchTemplate)
		}
		return out, err
	})
	register(s, "DeleteLaunchTemplate", func(r request, in *DeleteLaunchTemplateRequest) (*DeleteLaunchTemplateResult, error) {
		t, err := lookupTemplate(r, in.LaunchTemplateId, in.LaunchTemplateName)
		if err != nil {
			return nil, err
		}
		return &DeleteLaunchTemplateResult{LaunchTemplate: &t.LaunchTemplate}, erase(r, templates, t.LaunchTemplateId)
	})
	register(s, "ModifyLaunchTemplate", func(r request, in *ModifyLaunchTemplateRequest) (*ModifyLaunchTemplateResult, error) {
		t, err := lookupTemplate(r, in.LaunchTemplateId, in.LaunchTemplateName)
		if err != nil {
			return nil, err
		}
		v, err := lookupVersion(t, in.DefaultVersion)
		if err != nil {
			return nil, err
		}
		t.DefaultVersionNumber = v.VersionNumber
		return &ModifyLaunchTemplateResult{LaunchTemplate: &t.LaunchTemplate}, put(r, templates, t.LaunchTemplateId, t)
	})
	register(s, "CreateLaunchTemplateVersion", func(r request, in *CreateLaunchTemplateVersionRequest) (*CreateLaunchTemplateVersionResult, error) {
		t, err := lookupTemplate(r, in.LaunchTemplateId, in.LaunchTemplateName)
		if err != nil {
			return nil, err
		}
		var base *ResponseLaunchTemplateData
		if in.SourceVersion != "" {
			v, err := lookupVersion(t, in.SourceVersion)
			if err != nil {
				return nil, err
			}
			base = v.LaunchTemplateData
		}
		data, err := overlay[ResponseLaunchTemplateData](base, in.LaunchTemplateData)
		if err != nil {
			return nil, err
		}
		v := addVersion(r, &t, in.VersionDescription, data)
		return &CreateLaunchTemplateVersionResult{LaunchTemplateVersion: &v}, put(r, templates, t.LaunchTemplateId, t)
	})
	register(s, "DescribeLaunchTemplateVersions", func(r request, in *DescribeLaunchTemplateVersionsRequest) (*DescribeLaunchTemplateVersionsResult, error) {
		t, err := lookupTemplate(r, in.LaunchTemplateId, in.LaunchTemplateName)
		if err != nil {
			return nil, err
		}
		out := &DescribeLaunchTemplateVersionsResult{LaunchTemplateVersions: []LaunchTemplateVersion{}}
		for i := len(t.Versions) - 1; i >= 0; i-- {
			v := t.Versions[i]
			v.DefaultVersion = ptr(val(v.VersionNumber) == val(t.DefaultVersionNumber))
			if len(in.Versions) > 0 && !slices.ContainsFunc(in.Versions, func(x string) bool { n, _ := versionNumber(t, x); return n == val(v.VersionNumber) }) {
				continue
			}
			minimum, _ := strconv.ParseInt(in.MinVersion, 10, 64)
			maximum, _ := strconv.ParseInt(in.MaxVersion, 10, 64)
			if val(v.VersionNumber) < minimum || maximum > 0 && val(v.VersionNumber) > maximum {
				continue
			}
			if matches(in.Filters, nil, fields{"is-default-version": {fmt.Sprint(val(v.DefaultVersion))}, "image-id": {v.LaunchTemplateData.ImageId}, "instance-type": {v.LaunchTemplateData.InstanceType}}) {
				out.LaunchTemplateVersions = append(out.LaunchTemplateVersions, v)
			}
		}
		return out, nil
	})
	register(s, "DeleteLaunchTemplateVersions", func(r request, in *DeleteLaunchTemplateVersionsRequest) (*DeleteLaunchTemplateVersionsResult, error) {
		t, err := lookupTemplate(r, in.LaunchTemplateId, in.LaunchTemplateName)
		if err != nil {
			return nil, err
		}
		out := &DeleteLaunchTemplateVersionsResult{}
		for _, number := range in.Versions {
			v, err := lookupVersion(t, number)
			if err != nil {
				return nil, err
			}
			if val(v.DefaultVersion) {
				return nil, invalid("The default launch template version cannot be deleted.")
			}
			t.Versions = slices.DeleteFunc(t.Versions, func(x LaunchTemplateVersion) bool { return val(v.VersionNumber) == val(x.VersionNumber) })
			out.SuccessfullyDeletedLaunchTemplateVersions = append(out.SuccessfullyDeletedLaunchTemplateVersions, DeleteLaunchTemplateVersionsResponseSuccessItem{LaunchTemplateId: t.LaunchTemplateId, LaunchTemplateName: t.LaunchTemplateName, VersionNumber: v.VersionNumber})
		}
		t.LatestVersionNumber = t.Versions[len(t.Versions)-1].VersionNumber
		return out, put(r, templates, t.LaunchTemplateId, t)
	})
}

func addVersion(r request, t *templateRecord, description string, data ResponseLaunchTemplateData) LaunchTemplateVersion {
	t.Serial++
	t.LatestVersionNumber = ptr(t.Serial)
	v := LaunchTemplateVersion{LaunchTemplateId: t.LaunchTemplateId, LaunchTemplateName: t.LaunchTemplateName, VersionNumber: ptr(t.Serial), VersionDescription: description,
		DefaultVersion: ptr(t.Serial == val(t.DefaultVersionNumber)), CreateTime: stamp(r.s.now()), CreatedBy: t.CreatedBy, LaunchTemplateData: &data}
	t.Versions = append(t.Versions, v)
	return v
}
