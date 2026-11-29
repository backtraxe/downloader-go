package coolapk

import (
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"time"
)

const (
	appID      = "com.coolapk.market"
	appVersion = "16.4.0"
	apiVersion = "16"

	// deviceIDLen is the length of the random device ID used in the App token.
	deviceIDLen = 10
)

// newToken returns a coolapk App token and the device ID bound to it.
//
// The API accepts the classic token algorithm:
//
//	token = md5(base64("token://com.coolapk.market/<secret>?<md5(ts)>$<device>&com.coolapk.market")) + device + "0x" + hex(ts)
func newToken() (token string, device string) {
	device = newDeviceID()
	ts := time.Now().Unix()

	timeHex := fmt.Sprintf("0x%x", ts)
	timeSum := md5.Sum([]byte(fmt.Sprintf("%d", ts)))
	timeMD5 := hex.EncodeToString(timeSum[:])

	raw := fmt.Sprintf(
		"token://com.coolapk.market/c67ef5943784d09750dcfbb31020f0ab?%s$%s&%s",
		timeMD5, device, appID,
	)
	encoded := base64.StdEncoding.EncodeToString([]byte(raw))
	sum := md5.Sum([]byte(encoded))

	token = hex.EncodeToString(sum[:]) + device + timeHex
	return token, device
}

// newDeviceID returns a random lowercase hex device ID.
func newDeviceID() string {
	var data [deviceIDLen / 2]byte
	if _, err := rand.Read(data[:]); err != nil {
		return fallbackDeviceID()
	}
	return hex.EncodeToString(data[:])
}

// fallbackDeviceID is used only if crypto/rand fails, which is extremely rare.
func fallbackDeviceID() string {
	digits := "0123456789abcdef"
	out := make([]byte, deviceIDLen)
	for i := range out {
		out[i] = digits[i%len(digits)]
	}
	return string(out)
}

// appHeaders builds the Android App request headers accepted by the coolapk
// public App API.
func appHeaders(token, device string) http.Header {
	h := http.Header{}
	h.Set("User-Agent", coolapkUA(device))
	h.Set("X-Requested-With", "XMLHttpRequest")
	h.Set("X-Sdk-Int", "36")
	h.Set("X-Sdk-Locale", "zh-CN")
	h.Set("X-App-Id", appID)
	h.Set("X-App-Token", token)
	h.Set("X-App-Version", appVersion)
	h.Set("X-Api-Version", apiVersion)
	h.Set("X-App-Device", device)
	h.Set("X-Dark-Mode", "0")
	h.Set("X-App-Channel", "coolapk")
	h.Set("X-App-Mode", "universal")
	h.Set("Referer", apiBase+"/?ref=CoolMarket/"+appVersion+"-2607021-universal")
	return h
}

// coolapkUA matches the App User-Agent format used by the open-source clients.
func coolapkUA(device string) string {
	return fmt.Sprintf(
		"Dalvik/2.1.0 (Linux; U; Android 16; %s) (#Build; OnePlus; %s; PJZ110_16.0.5.703(CN01); 16) "+
			"+CoolMarket/%s-2607021-universal",
		device, device, appVersion,
	)
}
