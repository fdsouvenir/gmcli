package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"github.com/spf13/cobra"

	"github.com/fdsouvenir/gmcli/internal/browserauth"
	"github.com/fdsouvenir/gmcli/internal/gm"
	"github.com/fdsouvenir/gmcli/internal/paths"
	"github.com/fdsouvenir/gmcli/internal/store"
	"go.mau.fi/mautrix-gmessages/pkg/libgm"
)

const maxCookieInputBytes = 1 << 20

var cookieHeaderPattern = regexp.MustCompile(`(?i)(?:cookie\s*:\s*|(?:--cookie|-b)\s+['"])([^'"\r\n]+)`)

type browserSignIn func(context.Context, browserauth.Options) (map[string]string, error)

type gaiaAuthenticator func(context.Context, paths.Layout, zerolog.Logger, map[string]string, gm.PairOptions, gm.EmojiRenderer) (*gm.PairResult, error)

// authDeps lets tests replace the browser and the pairing call.
type authDeps struct {
	signIn       browserSignIn
	authenticate gaiaAuthenticator
}

func authCmd() *cobra.Command {
	return authCmdWithDeps(authDeps{signIn: browserauth.SignIn, authenticate: gm.AuthenticateGaia})
}

func authCmdWithBrowser(signIn browserSignIn) *cobra.Command {
	return authCmdWithDeps(authDeps{signIn: signIn, authenticate: gm.AuthenticateGaia})
}

// authEvent is one line of the --json event stream written to stdout. Every
// line is a complete JSON object; the final line is either "complete" or
// "error". Cookie values never appear in events.
type authEvent struct {
	Event          string `json:"event"`
	Emoji          string `json:"emoji,omitempty"`
	Mode           string `json:"mode,omitempty"`
	Account        string `json:"account,omitempty"`
	PhoneID        string `json:"phone_id,omitempty"`
	SessionPath    string `json:"session_path,omitempty"`
	DevToolsSocket string `json:"devtools_socket,omitempty"`
	TargetID       string `json:"target_id,omitempty"`
	VirtualDisplay bool   `json:"virtual_display,omitempty"`
	Code           string `json:"code,omitempty"`
	Message        string `json:"message,omitempty"`
}

// Event names emitted by gmcli auth --json, in the order they can occur.
const (
	authEventBrowserStarting = "browser_starting"
	authEventBrowserReady    = browserauth.StageBrowserReady
	authEventSignedIn        = browserauth.StageSignedIn
	authEventValidating      = "validating"
	authEventEmoji           = "emoji"
	authEventWaitingForPhone = "waiting_for_phone"
	authEventComplete        = "complete"
	authEventError           = "error"
)

// authReporter renders progress either as human text on stderr or as
// line-delimited JSON on stdout.
type authReporter struct {
	json   bool
	stdout io.Writer
	stderr io.Writer
}

func (r authReporter) emit(ev authEvent) {
	if !r.json {
		return
	}
	enc := json.NewEncoder(r.stdout)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(ev)
}

func (r authReporter) text(lines ...string) {
	if r.json {
		return
	}
	for _, line := range lines {
		fmt.Fprintln(r.stderr, line)
	}
}

func authCmdWithDeps(deps authDeps) *cobra.Command {
	var browserPath string
	var browserTimeout time.Duration
	var cookieFile string
	var forceNew bool
	var allowInsecure bool
	var account string
	var devToolsSocket string
	c := &cobra.Command{
		Use:   "auth",
		Short: "Pair with Google Messages using a Google Account",
		Long: "Pair gmcli using the Google Account/emoji flow used by Messages for Web. " +
			"Run gmcli auth to open a temporary Chrome, Chromium or Edge window, sign in " +
			"with the account selected on your phone, then tap the matching emoji. " +
			"The browser closes automatically; no cookie file is needed. " +
			"An existing pairing is refreshed when possible.\n\n" +
			"For remote servers or manual input, --cookies-file accepts JSON or a copied " +
			"/web/config cURL request; - reads stdin. See the README's manual sign-in instructions. " +
			"Credentials are saved only in $STORE/session.json (mode 0600) and are never printed.\n\n" +
			"With --json, progress is streamed to stdout as one JSON object per line " +
			"(browser_starting, browser_ready, signed_in, validating, emoji, waiting_for_phone, " +
			"then complete or error). Error events carry a stable code such as wrong_emoji " +
			"or no_devices. See the README for the full list.\n\n" +
			"--account names the Google Account you intend to pair. The sign-in page opens on " +
			"that account, and pairing stops with code wrong_account before the emoji step if " +
			"Google reports a different one, or if the saved pairing belongs to another account.\n\n" +
			"--devtools-socket PATH runs the sign-in browser on this machine for a viewer: the " +
			"browser's DevTools endpoint is relayed over a private Unix socket (mode 0600) so a " +
			"program running as you can show the window and forward clicks and keys. Without a " +
			"desktop display, gmcli starts a virtual X server (Xvfb) for the browser; Google refuses " +
			"headless Chrome, so a real display is required. The browser_ready event carries the " +
			"socket path and the page target id.",
		Example: "  gmcli auth\n" +
			"  gmcli auth --account you@gmail.com\n" +
			"  gmcli auth --new\n" +
			"  gmcli auth --browser /path/to/chrome\n" +
			"  gmcli --json auth\n" +
			"  gmcli --json auth --devtools-socket /run/user/1000/gmcli-signin.sock\n" +
			"  pbpaste | gmcli auth --cookies-file -",
		Args: noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			report := authReporter{json: flags.jsonOut, stdout: cmd.OutOrStdout(), stderr: cmd.ErrOrStderr()}
			err := runAuth(cmd, deps, report, authOptions{
				browserPath:    browserPath,
				browserTimeout: browserTimeout,
				cookieFile:     cookieFile,
				forceNew:       forceNew,
				allowInsecure:  allowInsecure,
				account:        account,
				devToolsSocket: devToolsSocket,
			})
			if err != nil {
				report.emit(authEvent{Event: authEventError, Code: errorCode(err), Message: err.Error()})
			}
			return err
		},
	}
	c.Flags().StringVar(&browserPath, "browser", "", "Chrome, Chromium or Edge executable for browser sign-in (auto-detected by default)")
	c.Flags().DurationVar(&browserTimeout, "browser-timeout", 5*time.Minute, "time allowed to sign in in the browser")
	c.Flags().StringVar(&cookieFile, "cookies-file", "", "cookie JSON or copied cURL file; use - for stdin")
	c.Flags().BoolVar(&forceNew, "new", false, "create a new phone pairing instead of refreshing an existing Gaia session")
	c.Flags().BoolVar(&allowInsecure, "allow-insecure-cookie-file", false, "allow group/world-readable cookie input files")
	c.Flags().StringVar(&account, "account", "", "Google Account address to pair; refuses any other account")
	c.Flags().StringVar(&devToolsSocket, "devtools-socket", "", "relay the sign-in browser's DevTools endpoint over this private Unix socket for a viewer")
	c.MarkFlagsMutuallyExclusive("browser", "cookies-file")
	c.MarkFlagsMutuallyExclusive("devtools-socket", "cookies-file")
	c.AddCommand(authStatusCmd())
	c.AddCommand(authRemoveCmd())
	return c
}

type authOptions struct {
	browserPath    string
	browserTimeout time.Duration
	cookieFile     string
	forceNew       bool
	allowInsecure  bool
	account        string
	devToolsSocket string
}

// validAccountAddress accepts the shape of an email address without trying to
// be a full RFC 5322 parser: one @, something on both sides, no whitespace.
func validAccountAddress(s string) bool {
	local, domain, ok := strings.Cut(s, "@")
	return ok && local != "" && domain != "" && !strings.ContainsAny(s, " \t\r\n") && !strings.Contains(domain, "@")
}

func runAuth(cmd *cobra.Command, deps authDeps, report authReporter, opts authOptions) error {
	if opts.browserTimeout <= 0 {
		return usageErrorf("--browser-timeout must be greater than zero")
	}
	if opts.account != "" && !validAccountAddress(opts.account) {
		return usageErrorf("--account must be an email address such as you@gmail.com")
	}
	ctx, cancel := signalContext(cmd.Context())
	defer cancel()

	paired := false
	pair := func(cookies map[string]string, attest func(context.Context) (*libgm.BotGuardToken, error)) error {
		paired = true
		layout, err := resolveLayout()
		if err != nil {
			return err
		}
		logger := newLogger()

		if err := invalidatePairingHealth(ctx, layout); err != nil {
			return err
		}
		report.emit(authEvent{Event: authEventValidating})
		report.text("Validating Google Account session...")
		pairOpts := gm.PairOptions{ForceNew: opts.forceNew, ExpectedAccount: opts.account, Attest: attest}
		res, err := deps.authenticate(ctx, layout, logger, cookies, pairOpts, func(emoji string) {
			report.emit(authEvent{Event: authEventEmoji, Emoji: emoji})
			report.emit(authEvent{Event: authEventWaitingForPhone})
			report.text(
				"On your phone, open Google Messages and tap this matching emoji:",
				"",
				"    "+emoji,
				"",
				"Waiting for confirmation... (Ctrl-C to cancel)",
			)
		})
		if err != nil {
			return fmt.Errorf("authenticate: %w", err)
		}
		report.emit(authEvent{
			Event:       authEventComplete,
			Mode:        res.Mode,
			Account:     res.Account,
			PhoneID:     res.PhoneID,
			SessionPath: res.SessionPath,
		})
		if !report.json {
			fmt.Fprintf(cmd.OutOrStdout(), "Google Messages %s for %s. session=%s\n", res.Mode, res.Account, res.SessionPath)
		}
		return nil

	}
	var cookies map[string]string
	var err error
	if opts.cookieFile != "" {
		var raw []byte
		raw, err = readCookieInput(opts.cookieFile, cmd.InOrStdin(), opts.allowInsecure)
		if err != nil {
			return err
		}
		cookies, err = parseGoogleCookies(raw)
		if err != nil {
			return wrapUsage(err)
		}
	} else {
		report.emit(authEvent{Event: authEventBrowserStarting})
		report.text(
			"Opening a temporary sign-in browser...",
			"Sign in with the Google Account selected under Google Messages → Device pairing on your phone.",
			"The window will close automatically when pairing is complete. Ctrl-C cancels.",
		)
		browserCtx, cancelBrowser := context.WithTimeout(ctx, opts.browserTimeout)
		cookies, err = deps.signIn(browserCtx, browserauth.Options{
			Complete:       pair,
			BrowserPath:    opts.browserPath,
			AccountHint:    opts.account,
			DevToolsSocket: opts.devToolsSocket,
			Progress: func(ev browserauth.Event) {
				report.emit(authEvent{
					Event:          ev.Stage,
					DevToolsSocket: ev.DevToolsSocket,
					TargetID:       ev.TargetID,
					VirtualDisplay: ev.VirtualDisplay,
				})
				switch ev.Stage {
				case browserauth.StageBrowserReady:
					if ev.DevToolsSocket != "" {
						report.text("Sign-in browser is running. Attach a viewer to " + ev.DevToolsSocket + " (DevTools over a Unix socket).")
					}
				case browserauth.StageSignedIn:
					report.text("Signed in. Preparing pairing...")
				}
			},
		})
		cancelBrowser()
		if err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	if paired {
		return nil
	}
	return pair(cookies, nil)
}

func readCookieInput(path string, stdin io.Reader, allowInsecure bool) ([]byte, error) {
	if path == "-" {
		return readLimitedCookieInput(stdin)
	}
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("cookie input file does not exist; run gmcli auth without --cookies-file for browser sign-in")
		}
		return nil, fmt.Errorf("open cookie input: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("cookie input %s is not a regular file", path)
	}
	if info.Size() > maxCookieInputBytes {
		return nil, fmt.Errorf("cookie input exceeds %d bytes", maxCookieInputBytes)
	}
	if !allowInsecure && info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("cookie input %s is group/world accessible (%04o); run `chmod 600 %s` or pass --allow-insecure-cookie-file", path, info.Mode().Perm(), path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open cookie input: %w", err)
	}
	defer f.Close()
	return readLimitedCookieInput(f)
}

func readLimitedCookieInput(r io.Reader) ([]byte, error) {
	limited := io.LimitReader(r, maxCookieInputBytes+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("read cookie input: %w", err)
	}
	if len(raw) > maxCookieInputBytes {
		return nil, fmt.Errorf("cookie input exceeds %d bytes", maxCookieInputBytes)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil, errorsWithoutInput()
	}
	return raw, nil
}

func errorsWithoutInput() error {
	return usageErrorf("cookie input is empty; provide a JSON object or copied /web/config cURL request")
}

func parseGoogleCookies(raw []byte) (map[string]string, error) {
	text := strings.TrimSpace(string(raw))
	parsed := make(map[string]string)
	if strings.HasPrefix(text, "{") {
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return nil, fmt.Errorf("parse cookie JSON: invalid object")
		}
	} else {
		cookieText := text
		if match := cookieHeaderPattern.FindStringSubmatch(text); len(match) == 2 {
			cookieText = match[1]
		}
		cookieText = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(cookieText), "Cookie:"))
		for _, field := range strings.Split(cookieText, ";") {
			name, value, ok := strings.Cut(strings.TrimSpace(field), "=")
			if !ok || name == "" || value == "" {
				continue
			}
			parsed[name] = value
		}
	}

	return browserauth.FilterCookies(parsed)
}

func invalidatePairingHealth(ctx context.Context, layout paths.Layout) error {
	st, err := store.Open(ctx, layout.Database)
	if err != nil {
		return err
	}
	defer st.Close()
	return st.ObserveHealth(ctx, "session_changed")
}
