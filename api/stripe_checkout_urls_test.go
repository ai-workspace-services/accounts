package api

import "testing"

func TestCheckoutURLsForXConnectMobile(t *testing.T) {
	client := &stripeClient{frontendURL: "https://console.svc.plus"}
	success, cancel := client.checkoutURLs("/panel/subscription?site=xconnect")
	if success != "https://xconnect.svc.plus/panel?checkout=success&session_id={CHECKOUT_SESSION_ID}" ||
		cancel != "https://xconnect.svc.plus/panel/subscription?checkout=cancelled" {
		t.Fatalf("unexpected XConnect checkout URLs: %q, %q", success, cancel)
	}

	success, cancel = client.checkoutURLs("/panel/subscription")
	if success != "https://console.svc.plus/panel/subscription?checkout=success&session_id={CHECKOUT_SESSION_ID}" ||
		cancel != "https://console.svc.plus/panel/subscription?checkout=cancelled" {
		t.Fatalf("unexpected console checkout URLs: %q, %q", success, cancel)
	}
}
