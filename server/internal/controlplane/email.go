package controlplane

import (
	"context"
	"fmt"
	"strings"

	"github.com/open-rails/authkit/iam"
	"github.com/open-rails/helpers/message"
)

// product names the product in the control plane's messages: its users sign in to
// OpenRails itself.
const product = "OpenRails"

// AuthKitSender hands the standalone server's AuthKit messages, worded, to
// the engine's sender, from the deployment's own address. A host with its
// own wording gives the server an authkit.EmailSender instead.
type AuthKitSender struct{ Sender message.Sender }

// Send words msg and sends it; one carrying a code or link is sensitive.
func (a AuthKitSender) Send(ctx context.Context, msg iam.EmailMessage) error {
	title, body, err := render(msg)
	if err != nil {
		return err
	}
	return a.Sender.Send(ctx, message.Message{To: message.Recipient{Email: msg.To}, Category: "authkit." + string(msg.Kind),
		Title: title, Body: body, Locale: "en", Sensitive: strings.TrimSpace(msg.Code) != "" || strings.TrimSpace(msg.Link) != ""})
}

// CheckHealth is the sender's.
func (a AuthKitSender) CheckHealth(ctx context.Context) error { return a.Sender.CheckHealth(ctx) }

func render(msg iam.EmailMessage) (subject, text string, err error) {
	code, link := strings.TrimSpace(msg.Code), strings.TrimSpace(msg.Link)
	switch msg.Kind {
	case iam.MessageVerification:
		intro := "Use the following verification details:"
		if msg.Purpose == iam.PurposeContactChange {
			intro = "Use the following details to confirm this change:"
		}
		lines := []string{intro}
		if code != "" {
			lines = append(lines, "Code: "+code)
		}
		if link != "" {
			lines = append(lines, "Verify link: "+link)
		}
		return fmt.Sprintf("Verify your %s account", product), strings.Join(lines, "\n"), nil
	case iam.MessageLoginCode:
		return fmt.Sprintf("Your %s login code", product), "Login code: " + code, nil
	case iam.MessagePasswordReset:
		return fmt.Sprintf("Reset your %s password", product), "Use this link to reset your password:\n" + link, nil
	case iam.MessageInvite:
		return fmt.Sprintf("You're invited to %s", product), fmt.Sprintf("You've been invited to join %s. Follow the link to create your account:\n%s", product, link), nil
	case iam.MessageWelcome:
		return fmt.Sprintf("Welcome to %s", product), fmt.Sprintf("Welcome to %s.", product), nil
	case iam.MessageContactChanged:
		ch := msg.ContactChange
		if ch == nil {
			return "", "", fmt.Errorf("email: contact_changed needs a ContactChange")
		}
		return fmt.Sprintf("Your %s %s was changed", product, ch.Field),
			fmt.Sprintf("The %s on your %s account was changed to %s. If this was not you, secure your account now.", ch.Field, product, ch.NewValue), nil
	case iam.MessageDeviceKeyEnrolled:
		key := msg.DeviceKey
		if key == nil {
			return "", "", fmt.Errorf("email: device_key_enrolled needs a DeviceKey")
		}
		device := strings.TrimSpace(key.Label)
		if device == "" {
			device = "A new device"
		}
		return fmt.Sprintf("A new device can sign in to your %s account", product),
			fmt.Sprintf("%s was enrolled on your %s account on %s and can now sign in as you. If this was not you, revoke it and secure your email now.", device, product, key.CreatedAt.UTC().Format("2006-01-02 15:04 UTC")), nil
	case iam.MessageMFAReset:
		return fmt.Sprintf("Two-step verification on your %s account was reset", product),
			fmt.Sprintf("An administrator removed the passkeys, second factors, backup codes and device keys of your %s account and signed it out everywhere. Set up two-step verification again when you next sign in. If you did not ask for this, contact support now.", product), nil
	}
	return "", "", fmt.Errorf("email: no template for AuthKit message kind %q", msg.Kind)
}
