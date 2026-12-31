package notifyproviders

import "strings"

// SummaryInput copies only display values. Credential fields carry presence only.
func (t *Transport) SummaryInput(channelType string, config map[string]any) map[string]any {
	out := map[string]any{"type": channelType}
	copyFields := func(dst, src map[string]any, keys ...string) {
		for _, key := range keys {
			v, ok := src[key]
			if !ok {
				continue
			}
			if credentialKeys[strings.ToLower(key)] {
				if text(v) != "" {
					dst[key] = "set"
				}
			} else {
				dst[key] = scalar(v)
			}
		}
	}
	switch channelType {
	case "email":
		copyFields(out, config, "mailer")
	case "smtp":
		copyFields(out, config, "host", "port", "from")
		out["secure"] = config["secure"] == true
		auth := map[string]any{}
		copyFields(auth, object(config["auth"]), "user", "pass")
		out["auth"] = auth
	case "resend":
		copyFields(out, config, "apiKey", "from")
	case "feishu-webhook", "dingtalk-webhook", "wecom-webhook":
		copyFields(out, config, "secret")
		if raw, ok := config["webhookUrl"].(string); ok {
			out["webhookUrl"] = ""
			if u, err := webhookURL(channelType, raw); err == nil {
				out["webhookUrl"] = "https://" + u.Hostname()
			}
		}
	case "sms":
		copyFields(out, config, "service", "signName")
		options := map[string]any{}
		switch out["service"] {
		case "aliyun":
			copyFields(options, object(config["aliyun"]), "accessKeyId", "accessKeySecret", "endpoint")
			out["aliyun"] = options
		case "tencent":
			copyFields(options, object(config["tencent"]), "secretId", "secretKey", "sdkAppId", "region")
			out["tencent"] = options
		}
		templates := map[string]bool{}
		for name := range object(config["templates"]) {
			templates[name] = true
		}
		out["templates"] = templates
	}
	return out
}

func fallback(value any, defaultValue string) string {
	if s := text(value); s != "" {
		return s
	}
	return defaultValue
}
