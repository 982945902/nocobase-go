package inapp

import (
	"net/http"

	"golang.org/x/text/language"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/locales"
)

type errorMessage int

const (
	authenticationRequired errorMessage = iota
	invalidPageToken
	notFound
)

var translations = []struct {
	locale   string
	messages [3]string
}{
	{"en-US", [3]string{"Authentication required.", "pageToken is not a token this list returned.", "Notification message was not found."}},
	{"de-DE", [3]string{"Anmeldung erforderlich.", "pageToken ist kein von dieser Liste zurückgegebenes Token.", "Die Benachrichtigung wurde nicht gefunden."}},
	{"es-ES", [3]string{"Debes iniciar sesión.", "pageToken no es un token devuelto por esta lista.", "No se encontró la notificación."}},
	{"fr-FR", [3]string{"Connexion requise.", "pageToken n’est pas un jeton renvoyé par cette liste.", "La notification est introuvable."}},
	{"id-ID", [3]string{"Anda harus masuk.", "pageToken bukan token yang diberikan oleh daftar ini.", "Notifikasi tidak ditemukan."}},
	{"ja-JP", [3]string{"サインインが必要です。", "pageToken は、この一覧が返したトークンではありません。", "通知メッセージが見つかりませんでした。"}},
	{"ko-KR", [3]string{"로그인이 필요합니다.", "pageToken이 이 목록에서 반환한 토큰이 아닙니다.", "알림 메시지를 찾을 수 없습니다."}},
	{"pt-BR", [3]string{"É necessário entrar.", "pageToken não é um token retornado por esta lista.", "A notificação não foi encontrada."}},
	{"ru-RU", [3]string{"Требуется вход в систему.", "Этот pageToken не относится к этому списку.", "Уведомление не найдено."}},
	{"vi-VN", [3]string{"Bạn cần đăng nhập.", "pageToken không phải là token do danh sách này trả về.", "Không tìm thấy thông báo."}},
	{"zh-CN", [3]string{"需要登录。", "pageToken 不是此列表返回的分页标记。", "未找到该站内信。"}},
	{"zh-TW", [3]string{"需要登入。", "pageToken 不是此列表傳回的權杖。", "找不到通知訊息。"}},
}

var inboxLocales = func() language.Matcher {
	tags := make([]language.Tag, len(translations))
	for i, entry := range translations {
		tags[i] = language.MustParse(entry.locale)
	}
	return language.NewMatcher(tags)
}()

func inboxError(r *http.Request, status apierror.Status, reason string, key errorMessage, field string) error {
	_, index := language.MatchStrings(inboxLocales, locales.Preference(r))
	translation := translations[index]
	localized := translation.messages[key]
	options := apierror.Options{
		Status: status, Reason: reason, Domain: "notificationInApp", Message: translations[0].messages[key],
		LocalizedMessage: &apierror.LocalizedMessage{Locale: translation.locale, Message: localized},
	}
	if field != "" {
		options.FieldViolations = []apierror.FieldViolation{{Field: field, Description: localized}}
	}
	return apierror.New(options)
}

func messageNotFound(r *http.Request) error {
	return inboxError(r, apierror.NotFoundStatus, "IN_APP_NOTIFICATION_NOT_FOUND", notFound, "")
}
