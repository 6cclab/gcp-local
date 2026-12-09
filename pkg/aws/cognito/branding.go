package cognito

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type uiCustomization struct {
	UserPoolId       string
	ClientId         string
	CSS              *string        `json:",omitempty"`
	ImageFile        []byte         `json:",omitempty"`
	ImageUrl         string         `json:",omitempty"`
	CSSVersion       string         `json:",omitempty"`
	CreationDate     *protocol.Time `json:",omitempty"`
	LastModifiedDate *protocol.Time `json:",omitempty"`
}

type uiOutput struct{ UICustomization *uiCustomization }

func (s *Service) ui(ctx context.Context, in *uiCustomization, update bool) (*uiOutput, error) {
	sc, _, err := s.pool(ctx, in.UserPoolId)
	if err != nil {
		return nil, err
	}
	key := firstOf(in.ClientId, "ALL")
	if key != "ALL" {
		if _, _, _, err := s.poolAndClient(ctx, in.UserPoolId, key); err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b, err := getObj[uiCustomization](ctx, sc.db, in.UserPoolId, "ui", key)
	if err != nil {
		return nil, err
	}
	if b == nil && !update && key != "ALL" {
		b, err = getObj[uiCustomization](ctx, sc.db, in.UserPoolId, "ui", "ALL")
		if err != nil {
			return nil, err
		}
	}
	if b == nil {
		b = &uiCustomization{UserPoolId: in.UserPoolId, ClientId: key}
	}
	if update {
		if b.CreationDate == nil {
			b.CreationDate = protocol.TimePtr(s.now())
		}
		b.LastModifiedDate = protocol.TimePtr(s.now())
		if in.CSS != nil {
			b.CSS = in.CSS
			b.CSSVersion = "1"
		}
		if in.ImageFile != nil {
			if len(in.ImageFile) > 0 && imageType(in.ImageFile) == "" {
				return nil, invalidParam("Unsupported image format.")
			}
			b.ImageFile = in.ImageFile
			b.ImageUrl = ""
			if len(b.ImageFile) > 0 {
				b.ImageUrl = s.issuer(in.UserPoolId) + "/branding-image?client_id=" + url.QueryEscape(key)
			}
		}
		if err := putObj(ctx, sc.db, in.UserPoolId, "ui", key, b); err != nil {
			return nil, err
		}
	}
	b.ImageFile = nil
	return &uiOutput{b}, nil
}

func imageType(data []byte) string {
	mime := http.DetectContentType(data)
	switch mime {
	case "image/png", "image/jpeg", "image/gif", "image/webp", "image/x-icon":
		return mime
	}
	return ""
}

type brandAsset struct {
	Bytes                          []byte `json:",omitempty"`
	Category, ColorMode, Extension string
}
type managedBranding struct {
	ManagedLoginBrandingId   string
	UserPoolId               string
	ClientId                 string          `json:",omitempty"`
	Assets                   []brandAsset    `json:",omitempty"`
	Settings                 json.RawMessage `json:",omitempty"`
	UseCognitoProvidedValues *bool           `json:",omitempty"`
	CreationDate             *protocol.Time  `json:",omitempty"`
	LastModifiedDate         *protocol.Time  `json:",omitempty"`
	ReturnMergedResources    bool            `json:",omitempty"`
}
type brandOutput struct{ ManagedLoginBranding *managedBranding }

func (s *Service) managedBrand(ctx context.Context, in *managedBranding, op string) (*brandOutput, error) {
	sc, _, err := s.pool(ctx, in.UserPoolId)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := in.ManagedLoginBrandingId
	if op == "create" || op == "client" {
		c, err := getObj[userPoolClient](ctx, sc.db, in.UserPoolId, "client", in.ClientId)
		if err != nil {
			return nil, err
		}
		if c == nil {
			return nil, clientNotFound(in.ClientId)
		}
		ref, err := getObj[string](ctx, sc.db, in.UserPoolId, "brand-client", in.ClientId)
		if err != nil {
			return nil, err
		}
		if ref != nil {
			key = *ref
		}
	}
	if op == "create" {
		if key != "" {
			return nil, fail("ManagedLoginBrandingExistsException", "Managed login branding already exists.")
		}
		in.ManagedLoginBrandingId = s.uuid()
		in.CreationDate = protocol.TimePtr(s.now())
		in.LastModifiedDate = in.CreationDate
		tx, err := sc.db.BeginTx(ctx, nil)
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		if err := putObj(ctx, tx, in.UserPoolId, "brand", in.ManagedLoginBrandingId, in); err != nil {
			return nil, err
		}
		if err := putObj(ctx, tx, in.UserPoolId, "brand-client", in.ClientId, in.ManagedLoginBrandingId); err != nil {
			return nil, err
		}
		return &brandOutput{in}, tx.Commit()
	}
	b, err := getObj[managedBranding](ctx, sc.db, in.UserPoolId, "brand", key)
	if err != nil {
		return nil, err
	}
	if b == nil {
		return nil, notFound("Managed login branding does not exist.")
	}
	switch op {
	case "update":
		if in.Settings != nil {
			b.Settings = in.Settings
		}
		if in.UseCognitoProvidedValues != nil {
			b.UseCognitoProvidedValues = in.UseCognitoProvidedValues
		}
		for _, asset := range in.Assets {
			found := false
			for i, old := range b.Assets {
				if old.Category == asset.Category && old.ColorMode == asset.ColorMode {
					b.Assets[i] = asset
					found = true
					break
				}
			}
			if !found {
				b.Assets = append(b.Assets, asset)
			}
		}
		b.LastModifiedDate = protocol.TimePtr(s.now())
		err = putObj(ctx, sc.db, in.UserPoolId, "brand", key, b)
	case "delete":
		tx, e := sc.db.BeginTx(ctx, nil)
		if e != nil {
			return nil, e
		}
		defer tx.Rollback()
		if e = delObj(ctx, tx, in.UserPoolId, "brand-client", b.ClientId); e != nil {
			return nil, e
		}
		if e = delObj(ctx, tx, in.UserPoolId, "brand", key); e != nil {
			return nil, e
		}
		err = tx.Commit()
	}
	return &brandOutput{b}, err
}

type brandingImage struct {
	data []byte
	mime string
}

func managedLogo(b *managedBranding) brandingImage {
	for _, category := range []string{"FORM_LOGO", "PAGE_HEADER_LOGO", "PAGE_FOOTER_LOGO"} {
		for _, mode := range []string{"DYNAMIC", "LIGHT", "DARK", ""} {
			for _, asset := range b.Assets {
				if asset.Category != category || asset.ColorMode != mode {
					continue
				}
				mime := imageType(asset.Bytes)
				if mime == "" && asset.Extension == "SVG" {
					decoder := xml.NewDecoder(bytes.NewReader(asset.Bytes))
					for {
						token, err := decoder.Token()
						if err != nil {
							break
						}
						if element, ok := token.(xml.StartElement); ok {
							if element.Name.Local == "svg" {
								mime = "image/svg+xml"
							}
							break
						}
					}
				}
				if mime != "" {
					return brandingImage{asset.Bytes, mime}
				}
			}
		}
	}
	return brandingImage{}
}

type brandColors struct{ Color, BackgroundColor, BorderColor, BodyColor, HeadingColor string }
type brandModes struct{ LightMode, DarkMode brandColors }

func brandCSS(settings json.RawMessage) string {
	var config struct {
		Components struct {
			PageBackground, PageText brandModes
			Form                     struct {
				brandModes
				BorderRadius *float64
			}
		}
		Categories struct {
			Global struct{ ColorSchemeMode string }
		}
	}
	if json.Unmarshal(settings, &config) != nil {
		return ""
	}
	form := config.Components.Form
	radius := ""
	if form.BorderRadius != nil && *form.BorderRadius >= 0 && *form.BorderRadius <= 100 {
		radius = fmt.Sprintf("border-radius:%gpx;", *form.BorderRadius)
	}
	rules := func(background, text, form brandColors) string {
		color := func(property, value string) string {
			value = strings.TrimPrefix(value, "#")
			if (len(value) == 6 || len(value) == 8) && !strings.ContainsFunc(value, func(c rune) bool { return !strings.ContainsRune("0123456789abcdefABCDEF", c) }) {
				return property + ":#" + value + ";"
			}
			return ""
		}
		return "body{" + color("background-color", background.Color) + color("color", text.BodyColor) + "}" +
			"h1{" + color("color", text.HeadingColor) + "}" +
			"main{" + color("background-color", form.BackgroundColor) + color("border-color", form.BorderColor) + radius + "}"
	}
	bg, text := config.Components.PageBackground, config.Components.PageText
	light, dark := rules(bg.LightMode, text.LightMode, form.LightMode), rules(bg.DarkMode, text.DarkMode, form.DarkMode)
	switch config.Categories.Global.ColorSchemeMode {
	case "DARK":
		return dark
	case "DYNAMIC":
		return light + "@media (prefers-color-scheme:dark){" + dark + "}"
	default:
		return light
	}
}

func loadBranding(ctx context.Context, sc scope, p *poolRecord, client string) (css string, logo brandingImage) {
	ui, _ := getObj[uiCustomization](ctx, sc.db, p.Pool.Id, "ui", client)
	if ui == nil {
		ui, _ = getObj[uiCustomization](ctx, sc.db, p.Pool.Id, "ui", "ALL")
	}
	if ui != nil {
		if ui.CSS != nil {
			css = *ui.CSS
		}
		logo = brandingImage{ui.ImageFile, imageType(ui.ImageFile)}
	}
	if ref, _ := getObj[string](ctx, sc.db, p.Pool.Id, "brand-client", client); ref != nil {
		if b, _ := getObj[managedBranding](ctx, sc.db, p.Pool.Id, "brand", *ref); b != nil {
			css += "\n" + brandCSS(b.Settings)
			if managed := managedLogo(b); managed.mime != "" {
				logo = managed
			}
		}
	}
	return
}

func (s *Service) hostedLogo(ctx context.Context, sc scope, p *poolRecord, c *userPoolClient) string {
	_, logo := loadBranding(ctx, sc, p, c.ClientId)
	if logo.mime == "" {
		return ""
	}
	return "/" + p.Pool.Id + "/branding-image?client_id=" + url.QueryEscape(c.ClientId)
}

func (s *Service) serveBranding(w http.ResponseWriter, r *http.Request, poolID, route string) {
	sc, p, err := s.findPool(r.Context(), poolID)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	css, logo := loadBranding(r.Context(), sc, p, r.URL.Query().Get("client_id"))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if route == "branding.css" {
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		w.Write([]byte(css))
		return
	}
	if logo.mime != "" {
		w.Header().Set("Content-Type", logo.mime)
		w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'; style-src 'unsafe-inline'")
		w.Write(logo.data)
		return
	}
	http.NotFound(w, r)
}

func (s *Service) registerBranding() {
	protocol.Register(s.table, "SetUICustomization", func(ctx context.Context, in *uiCustomization) (*uiOutput, error) { return s.ui(ctx, in, true) })
	protocol.Register(s.table, "GetUICustomization", func(ctx context.Context, in *uiCustomization) (*uiOutput, error) { return s.ui(ctx, in, false) })
	for name, op := range map[string]string{"CreateManagedLoginBranding": "create", "DescribeManagedLoginBranding": "describe", "DescribeManagedLoginBrandingByClient": "client", "UpdateManagedLoginBranding": "update"} {
		protocol.Register(s.table, name, func(ctx context.Context, in *managedBranding) (*brandOutput, error) {
			return s.managedBrand(ctx, in, op)
		})
	}
	protocol.Register(s.table, "DeleteManagedLoginBranding", func(ctx context.Context, in *managedBranding) (*struct{}, error) {
		_, err := s.managedBrand(ctx, in, "delete")
		return &struct{}{}, err
	})
}
