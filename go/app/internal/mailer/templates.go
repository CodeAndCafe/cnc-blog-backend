package mailer

import (
	"fmt"
	"html"
	"strings"
)

// NormalizeLocale maps arbitrary Accept-Language or locale strings to "vi", "en", or "ja".
func NormalizeLocale(raw string) string {
	lower := strings.ToLower(strings.TrimSpace(raw))
	if idx := strings.IndexAny(lower, ",;"); idx >= 0 {
		lower = lower[:idx]
	}
	if idx := strings.IndexAny(lower, "-_"); idx >= 0 {
		lower = lower[:idx]
	}
	switch lower {
	case "en":
		return "en"
	case "ja":
		return "ja"
	default:
		return "vi"
	}
}

func renderBrandedLayout(lang, preheader, badge, heading, bodyHTML, ctaLabel, ctaURL, footerNote string) string {
	escLang := html.EscapeString(lang)
	escPreheader := html.EscapeString(preheader)
	escBadge := html.EscapeString(badge)
	escHeading := html.EscapeString(heading)
	escFooter := html.EscapeString(footerNote)

	ctaBlock := ""
	if strings.TrimSpace(ctaLabel) != "" && strings.TrimSpace(ctaURL) != "" {
		escLabel := html.EscapeString(ctaLabel)
		escURL := html.EscapeString(ctaURL)
		ctaBlock = fmt.Sprintf(`
          <tr>
            <td style="padding: 8px 0 24px 0;">
              <a href="%s" style="display:inline-block;background-color:#006bd6;color:#ffffff;font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,Helvetica,Arial,sans-serif;font-size:15px;font-weight:600;line-height:1;text-decoration:none;padding:14px 24px;border-radius:10px;">%s</a>
            </td>
          </tr>
          <tr>
            <td style="padding: 0 0 20px 0;font-size:12px;line-height:1.6;color:#636366;word-break:break-all;">
              %s
            </td>
          </tr>`, escURL, escLabel, escURL)
	}

	return fmt.Sprintf(`<!doctype html>
<html lang="%s">
<head>
  <meta charset="utf-8" />
  <meta name="viewport" content="width=device-width,initial-scale=1" />
  <title>%s</title>
</head>
<body style="margin:0;padding:0;background-color:#f2f2f7;font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,Helvetica,Arial,sans-serif;color:#1c1c1e;">
  <div style="display:none;max-height:0;overflow:hidden;opacity:0;">%s</div>
  <table role="presentation" width="100%%" cellpadding="0" cellspacing="0" style="background-color:#f2f2f7;padding:32px 16px;">
    <tr>
      <td align="center">
        <table role="presentation" width="100%%" cellpadding="0" cellspacing="0" style="max-width:560px;background-color:#ffffff;border-radius:16px;border:1px solid #e5e5ea;overflow:hidden;">
          <tr>
            <td style="padding:28px 32px 16px 32px;border-bottom:1px solid #f0f0f5;">
              <span style="font-size:18px;font-weight:800;letter-spacing:-0.02em;color:#1c1c1e;">Code <span style="color:#a85218;">&amp;</span> Cafe</span>
              <span style="display:inline-block;margin-left:10px;padding:3px 10px;border-radius:999px;background-color:#eaf3ff;color:#0066cc;font-size:11px;font-weight:700;vertical-align:middle;">%s</span>
            </td>
          </tr>
          <tr>
            <td style="padding:28px 32px 8px 32px;">
              <h1 style="margin:0 0 14px 0;font-size:22px;line-height:1.3;font-weight:700;color:#1c1c1e;">%s</h1>
              <div style="font-size:15px;line-height:1.65;color:#3a3a3c;">%s</div>
            </td>
          </tr>
          <tr>
            <td style="padding:0 32px;">
              <table role="presentation" width="100%%" cellpadding="0" cellspacing="0">%s</table>
            </td>
          </tr>
          <tr>
            <td style="padding:20px 32px 26px 32px;background-color:#f9f9fc;border-top:1px solid #f0f0f5;font-size:12px;line-height:1.6;color:#636366;">
              %s<br />
              Code &amp; Cafe (codeandcafe.com)
            </td>
          </tr>
        </table>
      </td>
    </tr>
  </table>
</body>
</html>`, escLang, escHeading, escPreheader, escBadge, escHeading, bodyHTML, ctaBlock, escFooter)
}

// BuildAccountActivationEmail renders a localized account activation email for Code & Cafe.
func BuildAccountActivationEmail(locale, displayName, activateURL string, expiresHours int) (subject, htmlBody, textBody string) {
	lang := NormalizeLocale(locale)
	if expiresHours <= 0 {
		expiresHours = 24
	}
	name := strings.TrimSpace(displayName)
	if name == "" {
		switch lang {
		case "vi":
			name = "bạn"
		case "ja":
			name = "Code & Cafe ユーザー"
		default:
			name = "friend"
		}
	}
	escName := html.EscapeString(name)

	switch lang {
	case "en":
		subject = "Activate your Code & Cafe account"
		body := fmt.Sprintf(
			`<p style="margin:0 0 12px 0;">Hi <strong>%s</strong>,</p>`+
				`<p style="margin:0 0 12px 0;">Thanks for creating a Code &amp; Cafe account. Click the button below to verify your email address and activate your account.</p>`+
				`<p style="margin:0 0 8px 0;">This activation link will expire in <strong>%d hours</strong> and can only be used once. If the button does not work, copy and paste the fallback link below into your browser.</p>`,
			escName, expiresHours,
		)
		footer := "If you did not create a Code & Cafe account, you can safely ignore this email."
		htmlBody = renderBrandedLayout("en", subject, "Verify Email", "Activate your account", body, "Activate Account", activateURL, footer)
		textBody = fmt.Sprintf("Hi %s,\n\nThanks for signing up for Code & Cafe. Activate your account using the link below (valid for %d hours, single use):\n%s\n\nIf you did not create this account, you can safely ignore this email.\n", name, expiresHours, activateURL)
	case "ja":
		subject = "Code & Cafe アカウント有効化のご案内"
		body := fmt.Sprintf(
			`<p style="margin:0 0 12px 0;"><strong>%s</strong> さん、こんにちは。</p>`+
				`<p style="margin:0 0 12px 0;">Code &amp; Cafe へのご登録ありがとうございます。下のボタンをクリックしてメールアドレスを確認し、アカウントを有効化してください。</p>`+
				`<p style="margin:0 0 8px 0;">この有効化リンクは <strong>%d 時間</strong>有効で、1回のみ使用できます。ボタンが開かない場合は、下のリンクをブラウザにコピーしてアクセスしてください。</p>`,
			escName, expiresHours,
		)
		footer := "この登録に心当たりがない場合は、このメールを無視してください。"
		htmlBody = renderBrandedLayout("ja", subject, "メール認証", "アカウントを有効化してください", body, "アカウントを有効化する", activateURL, footer)
		textBody = fmt.Sprintf("%s さん\n\nCode & Cafe へのご登録ありがとうございます。以下のリンクからアカウントを有効化してください (%d時間有効、1回限り):\n%s\n\n心当たりがない場合は、このメールを無視してください。\n", name, expiresHours, activateURL)
	default:
		subject = "Kích hoạt tài khoản Code & Cafe của bạn"
		body := fmt.Sprintf(
			`<p style="margin:0 0 12px 0;">Chào <strong>%s</strong>,</p>`+
				`<p style="margin:0 0 12px 0;">Cảm ơn bạn đã đăng ký tài khoản tại Code &amp; Cafe. Nhấn nút bên dưới để xác thực địa chỉ email và kích hoạt tài khoản của bạn.</p>`+
				`<p style="margin:0 0 8px 0;">Liên kết kích hoạt này có hiệu lực trong <strong>%d giờ</strong> và chỉ dùng được một lần. Nếu nút không hoạt động, hãy sao chép liên kết bên dưới và dán vào trình duyệt.</p>`,
			escName, expiresHours,
		)
		footer := "Nếu bạn không đăng ký tài khoản Code & Cafe, hãy bỏ qua email này."
		htmlBody = renderBrandedLayout("vi", subject, "Xác thực email", "Kích hoạt tài khoản", body, "Kích hoạt tài khoản", activateURL, footer)
		textBody = fmt.Sprintf("Chào %s,\n\nCảm ơn bạn đã đăng ký Code & Cafe. Nhấn liên kết sau để kích hoạt tài khoản của bạn (hiệu lực %d giờ, dùng 1 lần):\n%s\n\nNếu bạn không đăng ký tài khoản này, hãy bỏ qua email này.\n", name, expiresHours, activateURL)
	}
	return subject, htmlBody, textBody
}

// BuildPasswordResetEmail renders a localized password reset email for Code & Cafe.
func BuildPasswordResetEmail(locale, displayName, resetURL string, expiresMinutes int) (subject, htmlBody, textBody string) {
	lang := NormalizeLocale(locale)
	name := strings.TrimSpace(displayName)
	if name == "" {
		name = "friend"
		if lang == "vi" {
			name = "ban"
		}
	}
	escName := html.EscapeString(name)

	switch lang {
	case "en":
		subject = "Reset your Code & Cafe password"
		body := fmt.Sprintf(
			`<p style="margin:0 0 12px 0;">Hi <strong>%s</strong>,</p>`+
				`<p style="margin:0 0 12px 0;">We received a request to reset your Code &amp; Cafe password. Click the button below to choose a new password.</p>`+
				`<p style="margin:0 0 8px 0;">This link will expire in <strong>%d minutes</strong> and can only be used once.</p>`,
			escName, expiresMinutes,
		)
		footer := "If you did not request a password reset, you can safely ignore this email."
		htmlBody = renderBrandedLayout("en", subject, "Security", "Reset your password", body, "Reset Password", resetURL, footer)
		textBody = fmt.Sprintf("Hi %s,\n\nReset your Code & Cafe password using the link below (valid for %d minutes, single use):\n%s\n\nIf you did not request this, you can safely ignore this email.\n", name, expiresMinutes, resetURL)
	case "ja":
		subject = "Code & Cafe パスワード再設定のご案内"
		body := fmt.Sprintf(
			`<p style="margin:0 0 12px 0;"><strong>%s</strong> さん、こんにちは。</p>`+
				`<p style="margin:0 0 12px 0;">Code &amp; Cafe のパスワード再設定リクエストを受け付けました。下のボタンから新しいパスワードを設定してください。</p>`+
				`<p style="margin:0 0 8px 0;">このリンクは <strong>%d 分間</strong>有効で、1回のみ使用できます。</p>`,
			escName, expiresMinutes,
		)
		footer := "このリクエストに心当たりがない場合は、このメールを無視してください。"
		htmlBody = renderBrandedLayout("ja", subject, "Security", "パスワードの再設定", body, "パスワードを再設定する", resetURL, footer)
		textBody = fmt.Sprintf("%s さん\n\n以下のリンクから Code & Cafe のパスワードを再設定してください (%d分間有効・1回限り):\n%s\n\n心当たりがない場合は無視してください。\n", name, expiresMinutes, resetURL)
	default:
		subject = "Đặt lại mật khẩu tài khoản Code & Cafe"
		body := fmt.Sprintf(
			`<p style="margin:0 0 12px 0;">Chào <strong>%s</strong>,</p>`+
				`<p style="margin:0 0 12px 0;">Chúng tôi vừa nhận được yêu cầu đặt lại mật khẩu cho tài khoản Code &amp; Cafe của bạn. Nhấn nút bên dưới để tạo mật khẩu mới.</p>`+
				`<p style="margin:0 0 8px 0;">Liên kết này có hiệu lực trong <strong>%d phút</strong> và chỉ dùng được một lần.</p>`,
			escName, expiresMinutes,
		)
		footer := "Nếu bạn không gửi yêu cầu này, hãy bỏ qua email để giữ tài khoản an toàn."
		htmlBody = renderBrandedLayout("vi", subject, "Bảo mật", "Đặt lại mật khẩu", body, "Đặt lại mật khẩu", resetURL, footer)
		textBody = fmt.Sprintf("Chào %s,\n\nNhấn liên kết sau để đặt lại mật khẩu tài khoản Code & Cafe (hiệu lực %d phút, dùng 1 lần):\n%s\n\nNếu bạn không yêu cầu, hãy bỏ qua email này.\n", name, expiresMinutes, resetURL)
	}
	return subject, htmlBody, textBody
}

// BuildPasswordChangedEmail notifies a user after a successful password reset.
func BuildPasswordChangedEmail(locale, displayName, loginURL string) (subject, htmlBody, textBody string) {
	lang := NormalizeLocale(locale)
	name := strings.TrimSpace(displayName)
	if name == "" {
		name = "Code & Cafe member"
	}
	escName := html.EscapeString(name)

	switch lang {
	case "en":
		subject = "Your Code & Cafe password was updated"
		body := fmt.Sprintf(
			`<p style="margin:0 0 12px 0;">Hi <strong>%s</strong>,</p>`+
				`<p style="margin:0 0 12px 0;">Your Code &amp; Cafe account password has been changed successfully. You can now sign in with your new password.</p>`,
			escName,
		)
		footer := "If you did not make this change, please reset your password immediately or contact the Code & Cafe team."
		htmlBody = renderBrandedLayout("en", subject, "Security", "Password updated", body, "Sign in to Code & Cafe", loginURL, footer)
		textBody = fmt.Sprintf("Hi %s,\n\nYour Code & Cafe password was updated successfully.\nSign in: %s\n", name, loginURL)
	case "ja":
		subject = "Code & Cafe のパスワードが変更されました"
		body := fmt.Sprintf(
			`<p style="margin:0 0 12px 0;"><strong>%s</strong> さん、こんにちは。</p>`+
				`<p style="margin:0 0 12px 0;">Code &amp; Cafe アカウントのパスワードが正常に更新されました。新しいパスワードでログインできます。</p>`,
			escName,
		)
		footer := "この変更に心当たりがない場合は、すぐにパスワードを再設定してください。"
		htmlBody = renderBrandedLayout("ja", subject, "Security", "パスワード更新完了", body, "ログイン画面へ", loginURL, footer)
		textBody = fmt.Sprintf("%s さん\n\nCode & Cafe のパスワードが更新されました。\nログイン: %s\n", name, loginURL)
	default:
		subject = "Mật khẩu Code & Cafe của bạn đã được cập nhật"
		body := fmt.Sprintf(
			`<p style="margin:0 0 12px 0;">Chào <strong>%s</strong>,</p>`+
				`<p style="margin:0 0 12px 0;">Mật khẩu tài khoản Code &amp; Cafe của bạn vừa được thay đổi thành công. Bạn có thể đăng nhập bằng mật khẩu mới ngay bây giờ.</p>`,
			escName,
		)
		footer := "Nếu bạn không thực hiện thay đổi này, vui lòng đặt lại mật khẩu ngay lập tức."
		htmlBody = renderBrandedLayout("vi", subject, "Bảo mật", "Đã cập nhật mật khẩu", body, "Đăng nhập Code & Cafe", loginURL, footer)
		textBody = fmt.Sprintf("Chào %s,\n\nMật khẩu tài khoản Code & Cafe của bạn đã được cập nhật thành công.\nĐăng nhập: %s\n", name, loginURL)
	}
	return subject, htmlBody, textBody
}

// BuildWelcomeEmail renders a localized welcome email sent after registration or first SSO sign-in.
func BuildWelcomeEmail(locale, displayName, username, appURL string) (subject, htmlBody, textBody string) {
	lang := NormalizeLocale(locale)
	name := strings.TrimSpace(displayName)
	if name == "" {
		name = strings.TrimSpace(username)
	}
	if name == "" {
		name = "Code & Cafe member"
	}
	escName := html.EscapeString(name)
	baseURL := strings.TrimRight(strings.TrimSpace(appURL), "/")
	if baseURL == "" || baseURL == "undefined" {
		baseURL = "https://codeandcafe.com"
	}
	profileURL := baseURL
	if strings.TrimSpace(username) != "" {
		profileURL = baseURL + "/" + strings.TrimSpace(username)
	}

	switch lang {
	case "en":
		subject = "Welcome to Code & Cafe"
		body := fmt.Sprintf(
			`<p style="margin:0 0 12px 0;">Welcome aboard, <strong>%s</strong>!</p>`+
				`<p style="margin:0 0 12px 0;">Your Code &amp; Cafe account is ready. You can publish engineering posts, join live discussions, and customize your public developer CV portfolio.</p>`,
			escName,
		)
		footer := "You received this email because a new Code & Cafe account was created with this address."
		htmlBody = renderBrandedLayout("en", subject, "Welcome", "Welcome to Code & Cafe", body, "Explore Code & Cafe", profileURL, footer)
		textBody = fmt.Sprintf("Welcome %s!\n\nYour Code & Cafe account is ready: %s\n", name, profileURL)
	case "ja":
		subject = "Code & Cafe へようこそ"
		body := fmt.Sprintf(
			`<p style="margin:0 0 12px 0;"><strong>%s</strong> さん、ようこそ！</p>`+
				`<p style="margin:0 0 12px 0;">Code &amp; Cafe アカウントの作成が完了しました。技術記事の投稿、ディスカッション、開発者CVポートフォリオの作成をすぐに始められます。</p>`,
			escName,
		)
		footer := "このメールアドレスで Code & Cafe アカウントが作成されたため送信しています。"
		htmlBody = renderBrandedLayout("ja", subject, "Welcome", "Code & Cafe へようこそ", body, "Code & Cafe を開く", profileURL, footer)
		textBody = fmt.Sprintf("%s さん、ようこそ！\n\nCode & Cafe アカウントの準備が整いました: %s\n", name, profileURL)
	default:
		subject = "Chào mừng bạn đến với Code & Cafe"
		body := fmt.Sprintf(
			`<p style="margin:0 0 12px 0;">Chào mừng <strong>%s</strong> gia nhập Code &amp; Cafe!</p>`+
				`<p style="margin:0 0 12px 0;">Tài khoản của bạn đã sẵn sàng. Bạn có thể viết bài chia sẻ kỹ thuật, trò chuyện cùng cộng đồng và tùy chỉnh trang CV lập trình viên công khai của riêng mình.</p>`,
			escName,
		)
		footer := "Bạn nhận được email này vì một tài khoản Code & Cafe mới vừa được đăng ký bằng địa chỉ email này."
		htmlBody = renderBrandedLayout("vi", subject, "Chào mừng", "Chào mừng đến với Code & Cafe", body, "Khám phá Code & Cafe", profileURL, footer)
		textBody = fmt.Sprintf("Chào mừng %s đến với Code & Cafe!\n\nTài khoản của bạn đã sẵn sàng tại: %s\n", name, profileURL)
	}
	return subject, htmlBody, textBody
}
