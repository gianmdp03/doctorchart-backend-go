package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"encoding/base64"
	"github.com/joho/godotenv"
	"github.com/syntah/doctorchart-backend-go/internal/api"
	"github.com/syntah/doctorchart-backend-go/internal/googlemeet"
	"github.com/syntah/doctorchart-backend-go/internal/mailclient"
	"github.com/syntah/doctorchart-backend-go/internal/notifications"
	"github.com/syntah/doctorchart-backend-go/internal/storage"
)

type Config struct {
	Notifications             notifications.Config
	GoogleMeet                googlemeet.Config
	Port                      string
	TLSCertFile               string
	TLSKeyFile                string
	TLSPort                   string
	DatabaseURL               string
	MediaDatabaseURL          string
	GatewaySecret             string
	BillingSecret             string
	EntitlementsSigningSecret string
	LimitsWebhookSecret       string
	BillingURL                string
	SchedulesEnabled          bool
	BookingsEnabled           bool
	StaffEnabled              bool
	StaffOrigin               string
	PublicBookingsEnabled     bool
	Storage                   storage.Config
}

func Load() (Config, error) {
	directory, err := localConfigDirectory()
	if err != nil {
		return Config{}, err
	}
	fileValues, err := godotenv.Read(filepath.Join(directory, ".env"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		// Parser errors can contain the offending line, including credentials.
		return Config{}, errors.New("Configuración inválida: no se pudo leer .env (directorio actual o raíz del módulo); revisá sus permisos y sintaxis.")
	}
	get := func(key, alias, fallback string) string {
		names := []string{key, strings.ToUpper(strings.NewReplacer(".", "_", "-", "_").Replace(key)), strings.ToUpper(strings.NewReplacer(".", "_", "-", "").Replace(key)), alias}
		if key == "app.security.gateway-secret" {
			names = []string{"GATEWAY_SHARED_SECRET", "APP_SECURITY_GATEWAY_SECRET", "APP_SECURITY_GATEWAYSECRET", key}
		}
		if key == "services.billing.shared-secret" {
			names = []string{"SERVICES_BILLING_SHARED_SECRET", "SERVICES_POINTLY_SHARED_SECRET", key, "services.pointly.shared-secret", "SERVICES_BILLING_SHAREDSECRET"}
		}
		for _, name := range names {
			if value, ok := os.LookupEnv(name); ok {
				return value
			}
		}
		for _, name := range names {
			if value, ok := fileValues[name]; ok {
				return value
			}
		}
		return fallback
	}
	values := map[string]string{}
	for _, item := range [][3]string{
		{"server.port", "PORT", "8083"}, {"app.security.gateway-secret", "GATEWAY_SHARED_SECRET", ""}, {"services.billing.shared-secret", "SERVICES_BILLING_SHARED_SECRET", ""}, {"services.billing.url", "SERVICES_BILLING_URL", ""},
		{"DATABASE_URL", "", ""},
		{"app.storage.type", "STORAGE_TYPE", "local"}, {"app.storage.studies-dir", "STUDIES_STORAGE_DIR", ""}, {"app.storage.s3.endpoint", "S3_ENDPOINT", ""}, {"app.storage.s3.bucket", "S3_BUCKET", ""}, {"app.storage.s3.access-key", "S3_ACCESS_KEY", ""}, {"app.storage.s3.secret-key", "S3_SECRET_KEY", ""}, {"app.storage.s3.region", "S3_REGION", "auto"},
		{"services.image-converter.url", "IMAGE_CONVERTER_URL", ""}, {"services.image-converter.api-key", "IMAGE_CONVERTER_API_KEY", ""}, {"app.storage.allow-study-image-transformation", "STUDIES_ALLOW_IMAGE_TRANSFORM", "false"},
	} {
		values[item[0]] = get(item[0], item[1], item[2])
	}
	c := Config{Port: values["server.port"], GatewaySecret: values["app.security.gateway-secret"], BillingSecret: values["services.billing.shared-secret"], BillingURL: values["services.billing.url"]}
	c.EntitlementsSigningSecret = get("doctorchart.entitlements-signing-secret", "DOCTORCHART_ENTITLEMENTS_SIGNING_SECRET", "")
	c.LimitsWebhookSecret = get("services.doctorchart.limits-webhook-secret", "SERVICES_DOCTORCHART_LIMITS_WEBHOOK_SECRET", "")
	c.TLSCertFile = get("server.tls.cert-file", "DOCTORCHART_TLS_CERT_FILE", "")
	c.TLSKeyFile = get("server.tls.key-file", "DOCTORCHART_TLS_KEY_FILE", "")
	c.TLSPort = get("server.tls.port", "DOCTORCHART_TLS_PORT", "")
	parseBool := func(raw, errMsg string) (bool, error) {
		switch raw {
		case "true":
			return true, nil
		case "false":
			return false, nil
		default:
			return false, errors.New(errMsg)
		}
	}
	if c.SchedulesEnabled, err = parseBool(get("features.schedules.enabled", "SCHEDULES_ENABLED", "false"), "Configuración inválida: SCHEDULES_ENABLED debe ser true o false."); err != nil {
		return c, err
	}
	if c.BookingsEnabled, err = parseBool(get("features.bookings.enabled", "BOOKINGS_ENABLED", "false"), "Configuración inválida: BOOKINGS_ENABLED debe ser true o false."); err != nil {
		return c, err
	}
	if c.BookingsEnabled && !c.SchedulesEnabled {
		return c, errors.New("BOOKINGS_ENABLED requiere SCHEDULES_ENABLED.")
	}
	if c.PublicBookingsEnabled, err = parseBool(get("features.public-bookings.enabled", "PUBLIC_BOOKINGS_ENABLED", "false"), "PUBLIC_BOOKINGS_ENABLED debe ser true o false"); err != nil {
		return c, err
	}
	if c.PublicBookingsEnabled && !c.BookingsEnabled {
		return c, errors.New("PUBLIC_BOOKINGS_ENABLED requiere BOOKINGS_ENABLED")
	}
	if c.StaffEnabled, err = parseBool(get("features.staff.enabled", "STAFF_ENABLED", "false"), "STAFF_ENABLED debe ser true o false"); err != nil {
		return c, err
	}
	c.StaffOrigin = get("features.staff.origin", "STAFF_ORIGIN", "")
	if c.StaffEnabled {
		origin, e := url.Parse(c.StaffOrigin)
		if !c.BookingsEnabled || e != nil || origin.Scheme != "https" || origin.Host == "" || origin.User != nil || origin.Path != "" || origin.RawQuery != "" || origin.Fragment != "" {
			return c, errors.New("STAFF_ENABLED requiere BOOKINGS_ENABLED y STAFF_ORIGIN HTTPS exacto sin path")
		}
	}
	notifyEnabled, err := parseBool(get("features.notifications.enabled", "NOTIFICATIONS_ENABLED", "false"), "NOTIFICATIONS_ENABLED debe ser true o false")
	if err != nil {
		return c, err
	}
	if notifyEnabled {
		var allowedOrigins []string
		for _, part := range strings.Split(get("notifications.allowed-origins", "NOTIFICATIONS_ALLOWED_ORIGINS", ""), ",") {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				allowedOrigins = append(allowedOrigins, trimmed)
			}
		}
		c.Notifications = notifications.Config{
			Enabled:           true,
			Key:               get("notifications.key", "NOTIFICATIONS_KEY", ""),
			PublicOrigin:      get("notifications.public-origin", "NOTIFICATIONS_PUBLIC_ORIGIN", ""),
			AllowedOrigins:    allowedOrigins,
			MailServiceURL:    get("notifications.mail-service.url", "NOTIFICATIONS_MAIL_SERVICE_URL", ""),
			MailServiceAPIKey: get("notifications.mail-service.api-key", "NOTIFICATIONS_MAIL_SERVICE_API_KEY", ""),
		}
		raw, e := base64.StdEncoding.DecodeString(c.Notifications.Key)
		if !c.BookingsEnabled || e != nil || len(raw) != 32 {
			return c, errors.New("NOTIFICATIONS_ENABLED requiere BOOKINGS_ENABLED y NOTIFICATIONS_KEY de32bytes base64")
		}
		origin, e := url.Parse(c.Notifications.PublicOrigin)
		if e != nil || origin.Scheme != "https" || origin.Host == "" || origin.User != nil || origin.Path != "" || origin.RawQuery != "" || origin.ForceQuery || origin.Fragment != "" {
			return c, errors.New("NOTIFICATIONS_PUBLIC_ORIGIN debe ser un origen HTTPS exacto")
		}
		for _, extra := range c.Notifications.AllowedOrigins {
			parsed, pe := url.Parse(extra)
			if pe != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
				return c, errors.New("NOTIFICATIONS_ALLOWED_ORIGINS debe contener orígenes HTTPS exactos separados por comas")
			}
		}
		if _, e = mailclient.New(c.Notifications.MailServiceURL, c.Notifications.MailServiceAPIKey, nil); e != nil {
			return c, e
		}
	}
	googleMeetEnabled, err := parseBool(get("features.google-meet.enabled", "GOOGLE_MEET_ENABLED", "false"), "GOOGLE_MEET_ENABLED debe ser true o false")
	if err != nil {
		return c, err
	}
	if googleMeetEnabled {
		var origins []string
		for _, part := range strings.Split(get("google.oauth.redirect-origins", "GOOGLE_OAUTH_REDIRECT_ORIGINS", ""), ",") {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				origins = append(origins, trimmed)
			}
		}
		c.GoogleMeet = googlemeet.Config{
			Enabled:         true,
			ClientID:        get("google.oauth.client-id", "GOOGLE_OAUTH_CLIENT_ID", ""),
			ClientSecret:    get("google.oauth.client-secret", "GOOGLE_OAUTH_CLIENT_SECRET", ""),
			EncryptionKey:   get("google.tokens.encryption-key", "GOOGLE_TOKENS_ENCRYPTION_KEY", ""),
			RedirectOrigins: origins,
		}
		if _, e := googlemeet.New(nil, c.GoogleMeet); e != nil {
			return c, e
		}
	}
	c.Storage = storage.Config{Type: values["app.storage.type"], Directory: values["app.storage.studies-dir"], Endpoint: values["app.storage.s3.endpoint"], Bucket: values["app.storage.s3.bucket"], AccessKey: values["app.storage.s3.access-key"], SecretKey: values["app.storage.s3.secret-key"], Region: values["app.storage.s3.region"]}
	allowStudyTransform, err := parseBool(values["app.storage.allow-study-image-transformation"], "Configuración inválida: STUDIES_ALLOW_IMAGE_TRANSFORM debe ser true o false.")
	if err != nil {
		return c, err
	}
	c.Storage.Converter = storage.ConverterConfig{URL: values["services.image-converter.url"], APIKey: values["services.image-converter.api-key"], AllowStudyTransformation: allowStudyTransform}
	port, err := strconv.Atoi(c.Port)
	if err != nil || port < 1 || port > 65535 {
		return c, fmt.Errorf("Configuración inválida: PORT.")
	}
	if (c.TLSCertFile == "") != (c.TLSKeyFile == "") {
		return c, errors.New("Configuración inválida: TLS requiere el certificado y su clave.")
	}
	if c.TLSPort != "" {
		tlsPort, err := strconv.Atoi(c.TLSPort)
		if err != nil || tlsPort < 1 || tlsPort > 65535 || tlsPort == port || c.TLSCertFile == "" {
			return c, errors.New("Configuración inválida: DOCTORCHART_TLS_PORT requiere TLS y un puerto distinto de PORT.")
		}
	}
	for _, item := range []struct{ name, value string }{{"GATEWAY_SHARED_SECRET", c.GatewaySecret}, {"SERVICES_BILLING_SHARED_SECRET", c.BillingSecret}} {
		if err := validateSharedSecret(item.name, item.value); err != nil {
			return c, err
		}
	}
	if c.GatewaySecret == c.BillingSecret {
		return c, fmt.Errorf("Configuración inválida: GATEWAY_SHARED_SECRET y SERVICES_BILLING_SHARED_SECRET deben ser distintos.")
	}
	if err := storage.ValidateConverterConfig(c.Storage.Converter); err != nil {
		return c, err
	}
	if c.Storage.Converter.APIKey != "" && (c.Storage.Converter.APIKey == c.GatewaySecret || c.Storage.Converter.APIKey == c.BillingSecret) {
		return c, errors.New("Configuración inválida: IMAGE_CONVERTER_API_KEY debe ser independiente de Gateway y Billing.")
	}
	for _, opt := range []struct{ name, value string }{
		{"DOCTORCHART_ENTITLEMENTS_SIGNING_SECRET", c.EntitlementsSigningSecret},
		{"SERVICES_DOCTORCHART_LIMITS_WEBHOOK_SECRET", c.LimitsWebhookSecret},
	} {
		if strings.TrimSpace(opt.value) == "" {
			continue
		}
		if err := validateSharedSecret(opt.name, opt.value); err != nil {
			return c, err
		}
		if opt.value == c.GatewaySecret || (c.Storage.Converter.APIKey != "" && opt.value == c.Storage.Converter.APIKey) {
			return c, fmt.Errorf("Configuración inválida: %s debe ser independiente de Gateway y Converter.", opt.name)
		}
	}
	if strings.TrimSpace(c.EntitlementsSigningSecret) != "" && c.EntitlementsSigningSecret == c.BillingSecret {
		return c, errors.New("Configuración inválida: DOCTORCHART_ENTITLEMENTS_SIGNING_SECRET debe ser distinto de SERVICES_BILLING_SHARED_SECRET.")
	}
	for _, key := range []string{"DATABASE_URL", "services.billing.url"} {
		if api.JavaBlank(values[key]) {
			return c, fmt.Errorf("Configuración inválida: %s es obligatorio.", key)
		}
	}
	raw := values["DATABASE_URL"]
	db, err := url.Parse(raw)
	if err != nil || strings.TrimSpace(raw) != raw ||
		(db.Scheme != "postgres" && db.Scheme != "postgresql") ||
		db.Hostname() == "" || strings.TrimSpace(strings.TrimPrefix(db.Path, "/")) == "" ||
		db.User == nil || strings.TrimSpace(db.User.Username()) == "" || db.Fragment != "" || db.Opaque != "" {
		return c, errors.New("Configuración inválida: DATABASE_URL debe ser una URL PostgreSQL con host, base y credenciales.")
	}
	password, present := db.User.Password()
	if !present || strings.TrimSpace(password) == "" {
		return c, errors.New("Configuración inválida: DATABASE_URL requiere una contraseña.")
	}
	if db.Port() != "" {
		port, err := strconv.Atoi(db.Port())
		if err != nil || port < 1 || port > 65535 {
			return c, errors.New("Configuración inválida: DATABASE_URL contiene un puerto inválido.")
		}
	}
	c.DatabaseURL = db.String()
	c.MediaDatabaseURL = get("MEDIA_DATABASE_URL", "", "")
	billingURL, err := url.Parse(c.BillingURL)
	if err != nil || billingURL.Hostname() == "" || billingURL.Scheme != "http" && billingURL.Scheme != "https" || billingURL.User != nil || billingURL.ForceQuery || strings.Contains(c.BillingURL, "#") || billingURL.RawQuery != "" || billingURL.Fragment != "" {
		return c, fmt.Errorf("Configuración inválida: services.billing.url debe ser una URL HTTP(S) sin credenciales, parámetros ni fragmentos.")
	}
	return c, nil
}

// EffectiveEntitlementsSigningSecret returns the dedicated HMAC verification
// key when configured, or falls back to BillingSecret.
func (c Config) EffectiveEntitlementsSigningSecret() string {
	if strings.TrimSpace(c.EntitlementsSigningSecret) != "" {
		return c.EntitlementsSigningSecret
	}
	return c.BillingSecret
}

// EffectiveLimitsWebhookSecret returns the dedicated limits-invalidation webhook
// secret when configured, or falls back to BillingSecret.
func (c Config) EffectiveLimitsWebhookSecret() string {
	if strings.TrimSpace(c.LimitsWebhookSecret) != "" {
		return c.LimitsWebhookSecret
	}
	return c.BillingSecret
}
