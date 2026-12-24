// Command permaily-host runs on the parent EC2 instance. It is untrusted by
// design: it forwards public TCP ports to the enclave over vsock and exposes
// an allowlisted CONNECT proxy on vsock for the enclave's outbound traffic,
// and a second one, the vendor egress, through which the enclave fetches
// vendors' client documents from any public name on 443 (ADR 0030). It also
// prints the enclave's log lines, which is the only output a production
// enclave has.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mdlayher/vsock"

	"github.com/permaily-org/permaily/internal/hostproxy"
)

// defaultEgress is everything the enclave may reach (docs/threat-model.md).
var defaultEgress = []string{
	"acme-v02.api.letsencrypt.org:443",
	"acme-staging-v02.api.letsencrypt.org:443",
	"kms.us-east-2.amazonaws.com:443",
	"dynamodb.us-east-2.amazonaws.com:443",
	"s3.us-east-2.amazonaws.com:443",
	"email.us-east-2.amazonaws.com:443", // SES: the service's own mail (sign-in messages)
	"cloudflare-dns.com:443",
	// Signing in with a provider (ADR 0017): where the enclave asks who signed
	// in. They are internal/idp's Hosts(), which the host does not link; a
	// test of cmd/permaily-enclave fails when the two differ.
	"oauth2.googleapis.com:443",     // Google: the code for an ID token
	"www.googleapis.com:443",        // Google: the keys its ID tokens are signed with
	"github.com:443",                // GitHub: the code for an access token
	"api.github.com:443",            // GitHub: who holds the token, and their addresses
	"graph.facebook.com:443",        // Meta: the code for an access token, and who holds it
	"login.microsoftonline.com:443", // Microsoft: the code for an ID token, and the keys it is signed with
	"api.openai.com:443",            // the model (ADR 0028): internal/decide/openai's Hosts()
	// Mail from providers (ADR 0042, Egress): the destinations of
	// internal/providers/egress's Policy, which the enclave enforces before
	// it connects; this list is defence in depth. Google's tokens and keys
	// are above. Microsoft's rows (Graph) join with Outlook's release only
	// (decision 18); login.microsoftonline.com is above, for signing in.
	"gmail.googleapis.com:443", // the Gmail API
	// The closed list of IMAP hosts (internal/providers/imap), on 993 only.
	"imap.mail.yahoo.com:993",
	"imap.aol.com:993",
	"imap.mail.me.com:993",
	"imap.fastmail.com:993",
	"imap.gmx.com:993",
	"imap.gmx.net:993",
	"imap.zoho.com:993",
	"imap.zoho.eu:993",
	"imappro.zoho.com:993",
}

func uint32Flag(dst *uint32) func(string) error {
	return func(s string) error {
		v, err := strconv.ParseUint(s, 10, 32)
		if err != nil {
			return err
		}
		*dst = uint32(v)
		return nil
	}
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	stop()
	os.Exit(code)
}

// run is the host until ctx is done, or until one of its parts fails:
// it answers the exit code, 2 for a wrong flag. The enclave's log lines
// go to out.
func run(ctx context.Context, args []string, out io.Writer, log *slog.Logger) int {
	var (
		fs         = flag.NewFlagSet("permaily-host", flag.ContinueOnError)
		cid        = uint32(16)
		forwards   = fs.String("forward", ":443=443,:25=25", "comma-separated tcp-listen-addr=enclave-vsock-port pairs")
		egressPort = uint32(8000)
		allow      = fs.String("egress-allow", strings.Join(defaultEgress, ","), "comma-separated host:port targets the enclave may reach")
		credsPort  = uint32(8002)
		imds       = fs.String("imds", "http://169.254.169.254", "instance metadata endpoint")
		logPort    = uint32(8003)
		vendorPort = uint32(8004)
	)
	fs.Func("log-port", "vsock port that receives the enclave's log lines; 0 disables (default 8003)", uint32Flag(&logPort))
	fs.Func("credentials-port", "vsock port serving the instance role credentials to the enclave (default 8002)", uint32Flag(&credsPort))
	fs.Func("enclave-cid", "vsock context ID of the enclave (default 16)", uint32Flag(&cid))
	fs.Func("egress-port", "vsock port for the enclave's CONNECT proxy (default 8000)", uint32Flag(&egressPort))
	fs.Func("vendor-egress-port", "vsock port for the vendor egress, the CONNECT proxy to any public name on 443 for vendors' documents (default 8004)", uint32Flag(&vendorPort))
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	errc := make(chan error, 8)
	for _, pair := range strings.Split(*forwards, ",") {
		addr, portStr, ok := strings.Cut(pair, "=")
		var port uint32
		if _, err := fmt.Sscan(portStr, &port); !ok || err != nil {
			log.Error("invalid -forward entry", "entry", pair)
			return 2
		}
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			log.Error("listen", "addr", addr, "err", err)
			return 1
		}
		// SMTP is the one port where how many connections one sender holds
		// is limited here (ADR 0026, "Admission").
		perAddress, refusal := 0, ""
		if strings.HasSuffix(addr, ":25") {
			perAddress, refusal = hostproxy.SMTPPerAddress, hostproxy.SMTPRefusal
		}
		log.Info("forwarding", "tcp", addr, "vsock_cid", cid, "vsock_port", port, "per_address", perAddress)
		go func() {
			errc <- hostproxy.Forward(ctx, ln, func(ctx context.Context) (net.Conn, error) {
				return vsock.DialContext(ctx, cid, port, nil)
			}, perAddress, refusal, log)
		}()
	}

	vl, err := vsock.Listen(egressPort, nil)
	if err != nil {
		log.Error("egress listen", "err", err)
		return 1
	}
	allowList := strings.Split(*allow, ",")
	log.Info("egress proxy", "vsock_port", egressPort, "allow", allowList)
	srv := &http.Server{
		Handler:           &hostproxy.ConnectProxy{Allow: allowList, Log: log},
		ReadHeaderTimeout: 10 * time.Second,
	}
	defer srv.Close()
	go func() { errc <- srv.Serve(vl) }()

	// The vendor egress (ADR 0030): any public name on 443, apart from the
	// allowlist above, which it does not widen. It logs kinds only.
	pl, err := vsock.Listen(vendorPort, nil)
	if err != nil {
		log.Error("vendor egress listen", "err", err)
		return 1
	}
	log.Info("vendor egress proxy", "vsock_port", vendorPort)
	vendorSrv := &http.Server{
		Handler:           &hostproxy.PublicProxy{Log: log},
		ReadHeaderTimeout: 10 * time.Second,
	}
	defer vendorSrv.Close()
	go func() { errc <- vendorSrv.Serve(pl) }()

	cl, err := vsock.Listen(credsPort, nil)
	if err != nil {
		log.Error("credentials listen", "err", err)
		return 1
	}
	log.Info("credentials endpoint", "vsock_port", credsPort)
	credSrv := &http.Server{Handler: &hostproxy.Credentials{IMDS: *imds}, ReadHeaderTimeout: 10 * time.Second}
	defer credSrv.Close()
	go func() { errc <- credSrv.Serve(cl) }()

	if logPort != 0 {
		ll, err := vsock.Listen(logPort, nil)
		if err != nil {
			log.Error("log listen", "err", err)
			return 1
		}
		log.Info("enclave logs", "vsock_port", logPort)
		go func() { errc <- hostproxy.Logs(ctx, ll, out) }()
	}

	select {
	case <-ctx.Done():
		return 0
	case err := <-errc:
		log.Error("stopped", "err", err)
		return 1
	}
}
