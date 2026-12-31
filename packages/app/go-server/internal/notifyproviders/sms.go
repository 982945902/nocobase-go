package notifyproviders

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/google/uuid"
	"nocobase.local/server/internal/notification"
)

const (
	aliyunEndpoint  = "dysmsapi.aliyuncs.com"
	tencentEndpoint = "sms.tencentcloudapi.com"
	tencentRegion   = "ap-guangzhou"
)

var e164 = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)
var position = regexp.MustCompile(`^[1-9][0-9]*$`)

func validateSMSConfig(config map[string]any, requireRegistered bool) error {
	service := text(config["service"])
	if strings.TrimSpace(service) == "" {
		return errors.New("SMS channel service is required, such as aliyun or tencent.")
	}
	switch service {
	case "type", "provider", "enabled", "service", "signName", "templates":
		return fmt.Errorf(`SMS channel service "%s" is not valid.`, service)
	}
	if !requiredText(config["signName"]) {
		return errors.New("SMS channel signName is required.")
	}
	units := 0
	for _, r := range text(config["signName"]) {
		units += utf16.RuneLen(r)
		if units > 64 {
			return errors.New("SMS channel signName is too long.")
		}
	}
	templates := object(config["templates"])
	if len(templates) == 0 {
		return errors.New("SMS channel templates must name at least one template.")
	}
	for _, raw := range templates {
		template := object(raw)
		if !requiredText(template["templateId"]) {
			return errors.New("Each SMS template needs a templateId.")
		}
		if rawParams, exists := template["params"]; exists {
			params := object(rawParams)
			if params == nil {
				return errors.New("SMS template params must map provider variable names to message variable names.")
			}
			for _, value := range params {
				if text(value) == "" {
					return errors.New("SMS template params must map provider variable names to message variable names.")
				}
			}
		}
	}
	if service != "aliyun" && service != "tencent" {
		if requireRegistered {
			return errors.New("SMS channel service must be aliyun or tencent.")
		}
		return nil
	}
	options := object(config[service])
	if _, present := config[service]; present && options == nil {
		return fmt.Errorf("SMS channel %s must be an object.", service)
	}
	var credentials []string
	var suffix string
	if service == "aliyun" {
		credentials, suffix = []string{"accessKeyId", "accessKeySecret"}, "aliyuncs.com"
	} else {
		credentials, suffix = []string{"secretId", "secretKey"}, "tencentcloudapi.com"
	}
	for _, key := range credentials {
		if !requiredText(options[key]) {
			if service == "aliyun" {
				return fmt.Errorf("aliyun.%s is required.", key)
			}
			return fmt.Errorf("%s.%s is required and must be a string.", service, key)
		}
	}
	if endpoint, exists := options["endpoint"]; exists {
		host := text(endpoint)
		if !hostName.MatchString(host) || !matchesHost(host, suffix) {
			return fmt.Errorf("%s.endpoint must be an official provider host without a port, path or query.", service)
		}
	}
	if service == "tencent" {
		if strings.TrimSpace(scalar(options["sdkAppId"])) == "" {
			return errors.New("tencent.sdkAppId is required.")
		}
		if region, exists := options["region"]; exists && (!requiredText(region) || strings.ContainsAny(text(region), "\r\n")) {
			return errors.New("tencent.region must be a region name.")
		}
	}
	return nil
}

func validateSMSMessage(config, message map[string]any) ([]any, error) {
	to, ok := addresses(message["to"])
	if !ok || len(to) > 100 {
		return nil, errors.New("SMS to must contain 1 to 100 phone numbers in E.164 form.")
	}
	recipients := make([]any, 0, len(to))
	seen := make(map[string]bool, len(to))
	for _, value := range to {
		phone := text(value)
		if !e164.MatchString(phone) {
			return nil, errors.New("SMS to must contain 1 to 100 phone numbers in E.164 form.")
		}
		if !seen[phone] {
			recipients = append(recipients, map[string]any{"phone": phone})
			seen[phone] = true
		}
	}
	if _, _, err := smsParameters(config, message); err != nil {
		return nil, err
	}
	return recipients, nil
}

func smsParameters(config, message map[string]any) (string, map[string]string, error) {
	if !onlyKeys(message, "to", "template", "params", "actionUrl") {
		return "", nil, errInvalidMessage
	}
	template := object(object(config["templates"])[text(message["template"])])
	if template == nil {
		return "", nil, errors.New("SMS template is not configured.")
	}
	values := object(message["params"])
	if values == nil && message["params"] != nil {
		return "", nil, errors.New("SMS params must be an object.")
	}
	for _, value := range values {
		s, ok := value.(string)
		if !ok || clip(s, 500, "") != s {
			return "", nil, errors.New("SMS params must be strings of at most 500 characters.")
		}
	}
	mapping := object(template["params"])
	params := make(map[string]string)
	if mapping != nil {
		for key, variable := range mapping {
			value, exists := values[text(variable)]
			if !exists {
				return "", nil, errors.New("SMS message is missing a template variable.")
			}
			params[key] = text(value)
		}
	} else {
		for key, value := range values {
			params[key] = text(value)
		}
	}
	return text(template["templateId"]), params, nil
}

func (t *Transport) sendSMS(ctx context.Context, config map[string]any, delivery notification.Delivery) error {
	phone := recipientValue(delivery.Recipient, "phone")
	if !e164.MatchString(phone) {
		return smsFailure("SMS_INVALID_PHONE")
	}
	template, params, err := smsParameters(config, delivery.Message)
	if err != nil {
		return smsFailure("SMS_PARAMS_INVALID")
	}
	sign := text(config["signName"])
	switch config["service"] {
	case "aliyun":
		return t.sendAliyun(ctx, object(config["aliyun"]), phone, sign, template, params)
	default:
		return t.sendTencent(ctx, object(config["tencent"]), phone, sign, template, params)
	}
}

func (t *Transport) sendAliyun(ctx context.Context, options map[string]any, phone, sign, template string, params map[string]string) error {
	endpoint := fallback(options["endpoint"], aliyunEndpoint)
	nonce, err := uuid.NewRandom()
	if err != nil {
		return failure("SMS_PROVIDER_UNAVAILABLE", "provider", "SMS request could not be prepared.", true, false)
	}
	encodedParams, _ := json.Marshal(params)
	phone = strings.TrimPrefix(phone, "+")
	if len(phone) == 13 {
		phone = strings.TrimPrefix(phone, "86")
	}
	values := url.Values{
		"AccessKeyId": {text(options["accessKeyId"])}, "Action": {"SendSms"}, "Format": {"JSON"},
		"PhoneNumbers": {phone}, "SignName": {sign}, "SignatureMethod": {"HMAC-SHA1"},
		"SignatureNonce": {nonce.String()}, "SignatureVersion": {"1.0"}, "TemplateCode": {template},
		"TemplateParam": {string(encodedParams)}, "Timestamp": {t.now().UTC().Format(time.RFC3339)}, "Version": {"2017-05-25"},
	}
	if region := text(options["regionId"]); region != "" {
		values.Set("RegionId", region)
	}
	mac := hmac.New(sha1.New, []byte(text(options["accessKeySecret"])+"&"))
	_, _ = io.WriteString(mac, "POST&%2F&"+aliyunEscape(aliyunForm(values)))
	values.Set("Signature", base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	result, err := t.post(ctx, "https://"+endpoint+"/", "application/x-www-form-urlencoded", []byte(aliyunForm(values)), make(http.Header))
	if err != nil {
		return smsRequestFailure(err)
	}
	if result.body == nil && result.status >= 200 && result.status < 300 {
		return smsFailure("SMS_PROVIDER_UNAVAILABLE")
	}
	code := text(result.body["Code"])
	if code == "OK" && result.status >= 200 && result.status < 300 {
		return nil
	}
	return smsRefusal(result.status, aliyunErrorCode(code))
}

func aliyunEscape(value string) string    { return strings.ReplaceAll(url.QueryEscape(value), "+", "%20") }
func aliyunForm(values url.Values) string { return strings.ReplaceAll(values.Encode(), "+", "%20") }

const tencentContentType = "application/json; charset=utf-8"

func (t *Transport) sendTencent(ctx context.Context, options map[string]any, phone, sign, template string, params map[string]string) error {
	endpoint := fallback(options["endpoint"], tencentEndpoint)
	paramSet, ok := tencentTemplateParams(params)
	if !ok {
		return smsFailure("SMS_PARAMS_INVALID")
	}
	payload, _ := json.Marshal(struct {
		PhoneNumberSet                    []string
		SmsSdkAppId, SignName, TemplateId string
		TemplateParamSet                  []string
	}{[]string{phone}, scalar(options["sdkAppId"]), sign, template, paramSet})
	now := t.now().UTC()
	timestamp := strconv.FormatInt(now.Unix(), 10)
	headers := http.Header{
		"X-Tc-Action": {"SendSms"}, "X-Tc-Version": {"2021-01-11"}, "X-Tc-Timestamp": {timestamp},
		"X-Tc-Region":   {fallback(options["region"], tencentRegion)},
		"Authorization": {tencentAuthorization(endpoint, text(options["secretId"]), text(options["secretKey"]), payload, now, timestamp)},
	}
	result, err := t.post(ctx, "https://"+endpoint+"/", tencentContentType, payload, headers)
	if err != nil {
		return smsRequestFailure(err)
	}
	if result.body == nil && result.status >= 200 && result.status < 300 {
		return smsFailure("SMS_PROVIDER_UNAVAILABLE")
	}
	response := object(result.body["Response"])
	if refusal := object(response["Error"]); refusal != nil {
		return smsRefusal(result.status, tencentErrorCode(text(refusal["Code"])))
	}
	statuses, _ := response["SendStatusSet"].([]any)
	code := ""
	if len(statuses) != 0 {
		code = text(object(statuses[0])["Code"])
	}
	if strings.EqualFold(code, "ok") && result.status >= 200 && result.status < 300 {
		return nil
	}
	return smsRefusal(result.status, tencentErrorCode(code))
}

func tencentAuthorization(host, id, secret string, payload []byte, now time.Time, timestamp string) string {
	const signedHeaders = "content-type;host;x-tc-action"
	date := now.Format("2006-01-02")
	scope := date + "/sms/tc3_request"
	canonical := strings.Join([]string{"POST", "/", "", "content-type:" + tencentContentType + "\nhost:" + host + "\nx-tc-action:sendsms\n", signedHeaders, hashHex(payload)}, "\n")
	signingKey := hmacSHA256(hmacSHA256(hmacSHA256([]byte("TC3"+secret), date), "sms"), "tc3_request")
	signature := hmacSHA256(signingKey, "TC3-HMAC-SHA256\n"+timestamp+"\n"+scope+"\n"+hashHex([]byte(canonical)))
	return "TC3-HMAC-SHA256 Credential=" + id + "/" + scope + ", SignedHeaders=" + signedHeaders + ", Signature=" + hex.EncodeToString(signature)
}

func hashHex(value []byte) string {
	digest := sha256.Sum256(value)
	return hex.EncodeToString(digest[:])
}

func hmacSHA256(key []byte, value string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = io.WriteString(mac, value)
	return mac.Sum(nil)
}

func tencentTemplateParams(params map[string]string) ([]string, bool) {
	values := make([]string, 0, len(params))
	positional := 0
	for name := range params {
		if position.MatchString(name) {
			positional++
		}
	}
	if positional == 0 {
		for _, name := range slices.Sorted(maps.Keys(params)) {
			values = append(values, params[name])
		}
		return values, true
	}
	if positional != len(params) {
		return nil, false
	}
	for i := 1; i <= len(params); i++ {
		value, ok := params[strconv.Itoa(i)]
		if !ok {
			return nil, false
		}
		values = append(values, value)
	}
	return values, true
}

func smsRequestFailure(err error) error {
	var deliveryErr *notification.DeliveryError
	if errors.As(err, &deliveryErr) {
		if deliveryErr.Category == "timeout" {
			return failure("SMS_ABORTED", "timeout", "SMS request timed out.", deliveryErr.Retryable, deliveryErr.Unknown)
		}
		return failure("SMS_PROVIDER_UNAVAILABLE", deliveryErr.Category, "SMS provider did not answer.", deliveryErr.Retryable, deliveryErr.Unknown)
	}
	return smsFailure("SMS_PROVIDER_UNAVAILABLE")
}

func smsRefusal(status int, code string) error {
	switch {
	case status >= 300 && status < 400:
		return smsFailure("SMS_ENDPOINT_INVALID")
	case code != "SMS_REJECTED":
		return smsFailure(code)
	case status == 401 || status == 403:
		return smsFailure("SMS_AUTH_FAILED")
	case status == 429:
		return smsFailure("SMS_RATE_LIMITED")
	case status >= 500 || status == 408:
		return smsFailure("SMS_PROVIDER_UNAVAILABLE")
	default:
		return smsFailure(code)
	}
}

func smsFailure(code string) error {
	category, detail := "provider", "The SMS provider rejected the message."
	switch code {
	case "SMS_SIGNATURE_INVALID":
		category, detail = "configuration", "The SMS signature is missing or unapproved. Check signName and the signature review status."
	case "SMS_TEMPLATE_INVALID":
		category, detail = "configuration", "The SMS template is missing, unapproved or does not match the message. Check the template ID."
	case "SMS_PARAMS_INVALID":
		category, detail = "content", "SMS template variables are missing or invalid. Check the template params mapping."
	case "SMS_INVALID_PHONE":
		category, detail = "recipient", "The SMS provider does not accept this phone number."
	case "SMS_AUTH_FAILED":
		category, detail = "authentication", "The SMS provider rejected the credentials. Check the credentials and their permission to send SMS."
	case "SMS_REGION_NOT_ALLOWED":
		category, detail = "configuration", "The SMS provider does not allow sending to this country or region."
	case "SMS_ENDPOINT_INVALID":
		category, detail = "configuration", "The SMS provider redirected the request. Check the endpoint setting."
	case "SMS_INSUFFICIENT_BALANCE":
		detail = "The SMS provider account has insufficient balance."
	case "SMS_RATE_LIMITED":
		category, detail = "rate_limit", "The SMS provider limited the sending frequency. Try again later."
	case "SMS_PROVIDER_UNAVAILABLE":
		detail = "The SMS provider is unavailable. The message may or may not have been sent."
	}
	return failure(code, category, detail, code == "SMS_RATE_LIMITED", code == "SMS_PROVIDER_UNAVAILABLE")
}

var aliyunCodes = map[string]string{
	"isv.SMS_SIGNATURE_ILLEGAL": "SMS_SIGNATURE_INVALID", "isv.SMS_SIGN_ILLEGAL": "SMS_SIGNATURE_INVALID", "isv.SIGN_NAME_ILLEGAL": "SMS_SIGNATURE_INVALID",
	"isv.SMS_TEMPLATE_ILLEGAL": "SMS_TEMPLATE_INVALID", "isv.TEMPLATE_MISSING_PARAMETERS": "SMS_PARAMS_INVALID", "isv.TEMPLATE_PARAMS_ILLEGAL": "SMS_PARAMS_INVALID",
	"isv.PARAM_LENGTH_LIMIT": "SMS_PARAMS_INVALID", "isv.PARAM_NOT_SUPPORT_URL": "SMS_PARAMS_INVALID", "isv.MOBILE_NUMBER_ILLEGAL": "SMS_INVALID_PHONE",
	"isv.INVALID_PARAMETERS": "SMS_INVALID_PHONE", "isv.BLACK_KEY_CONTROL_LIMIT": "SMS_INVALID_PHONE", "isv.AMOUNT_NOT_ENOUGH": "SMS_INSUFFICIENT_BALANCE",
	"isv.OUT_OF_SERVICE": "SMS_INSUFFICIENT_BALANCE", "isv.BUSINESS_LIMIT_CONTROL": "SMS_RATE_LIMITED", "isv.DAY_LIMIT_CONTROL": "SMS_RATE_LIMITED",
	"isv.MONTH_LIMIT_CONTROL": "SMS_RATE_LIMITED", "isv.MOBILE_COUNT_OVER_LIMIT": "SMS_RATE_LIMITED", "isv.SMS_TEST_SIGN_TEMPLATE_LIMIT": "SMS_RATE_LIMITED",
	"isv.DOMESTIC_NUMBER_NOT_SUPPORTED": "SMS_REGION_NOT_ALLOWED", "isv.INTERNATIONAL_NUMBER_NOT_SUPPORTED": "SMS_REGION_NOT_ALLOWED",
	"isv.ACCOUNT_NOT_EXISTS": "SMS_AUTH_FAILED", "isv.ACCOUNT_ABNORMAL": "SMS_AUTH_FAILED", "isp.RAM_PERMISSION_DENY": "SMS_AUTH_FAILED",
	"isp.SYSTEM_ERROR": "SMS_PROVIDER_UNAVAILABLE", "isv.SYSTEM_ERROR": "SMS_PROVIDER_UNAVAILABLE", "isp.UNKNOWN_ERROR": "SMS_PROVIDER_UNAVAILABLE",
	"SignatureDoesNotMatch": "SMS_AUTH_FAILED", "MissingAccessKeyId": "SMS_AUTH_FAILED",
}

func aliyunErrorCode(code string) string {
	if stable := aliyunCodes[code]; stable != "" {
		return stable
	}
	switch {
	case hasPrefix(code, "InvalidAccessKeyId", "Forbidden", "InvalidSecurityToken", "SecurityToken"):
		return "SMS_AUTH_FAILED"
	case containsAny(strings.ToUpper(code), "COUNTRY", "REGION", "INTERNATIONAL", "DOMESTIC") && containsAny(strings.ToUpper(code), "NOT_SUPPORT", "NOT_ALLOW", "NOT_OPEN"):
		return "SMS_REGION_NOT_ALLOWED"
	case strings.HasPrefix(code, "Throttling"):
		return "SMS_RATE_LIMITED"
	case hasPrefix(code, "ServiceUnavailable", "InternalError"):
		return "SMS_PROVIDER_UNAVAILABLE"
	default:
		return "SMS_REJECTED"
	}
}

func tencentErrorCode(code string) string {
	code = strings.ToLower(code)
	switch {
	case hasPrefix(code, "authfailure", "unauthorizedoperation", "invalidcredential"):
		return "SMS_AUTH_FAILED"
	case strings.Contains(code, "countryorregion") && containsAny(code, "blacklist", "notsupport", "forbid"):
		return "SMS_REGION_NOT_ALLOWED"
	case containsAny(code, "signature", "signname"):
		return "SMS_SIGNATURE_INVALID"
	case containsAny(code, "templateparam", "parameterformat"):
		return "SMS_PARAMS_INVALID"
	case strings.Contains(code, "template"):
		return "SMS_TEMPLATE_INVALID"
	case containsAny(code, "phone", "mobile") && !strings.Contains(code, "limit"):
		return "SMS_INVALID_PHONE"
	case containsAny(code, "insufficient", "balance", "arrear"):
		return "SMS_INSUFFICIENT_BALANCE"
	case containsAny(code, "frequency", "limit"):
		return "SMS_RATE_LIMITED"
	case hasPrefix(code, "internalerror", "serviceunavailable", "failedoperation.timeout", "unknownerror"):
		return "SMS_PROVIDER_UNAVAILABLE"
	default:
		return "SMS_REJECTED"
	}
}

func hasPrefix(value string, prefixes ...string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(value, prefix) {
			return true
		}
	}
	return false
}
