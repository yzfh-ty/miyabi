package pan

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

type LoginState string

const (
	LoginWaiting    LoginState = "waiting"
	LoginScanned    LoginState = "scanned"
	LoginAuthorized LoginState = "authorized"
	LoginExpired    LoginState = "expired"
	LoginCanceled   LoginState = "canceled"
)

// Login holds the temporary parameters for a 115 Cookie QR code.
type Login struct {
	QRContent string
	uid       string
	time      int64
	sign      string
}

type Tokens struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	ExpiresAt    time.Time `json:"expires_at"`
}

func (client *Client) LoginStatus(ctx context.Context, login *Login) (LoginState, error) {
	response, err := client.request(client.http.R().SetContext(ctx).SetQueryParams(map[string]string{
		"uid": login.uid, "time": strconv.FormatInt(login.time, 10), "sign": login.sign,
	}), http.MethodGet, qrcodeURL+"/get/status/")
	if err != nil {
		return "", err
	}
	var result authResponse[struct {
		Status int `json:"status"`
	}]
	if err = json.Unmarshal(response.Body(), &result); err != nil {
		return "", fmt.Errorf("decode 115 login status: %w", err)
	}
	if result.Message == "key invalid" || result.Error == "key invalid" {
		return LoginExpired, nil
	}
	if result.Error != "" {
		return "", &apiError{Code: result.Errno, Message: result.Error}
	}
	if result.State != 1 || result.Code != 0 {
		return "", &apiError{Code: result.Code, Message: result.Message}
	}
	// Only the statuses below say anything about the login. Everything else —
	// an empty payload, or a value we do not recognize — is a successful answer
	// that carries no news, so it must not abort a login the user is still
	// completing. The caller bounds how long it keeps waiting.
	switch result.Data.Status {
	case 1:
		return LoginScanned, nil
	case 2:
		return LoginAuthorized, nil
	case -1:
		return LoginExpired, nil
	case -2:
		return LoginCanceled, nil
	default:
		return LoginWaiting, nil
	}
}
