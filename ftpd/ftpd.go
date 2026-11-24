// A good old FTP server.
//
// This package relies on the goftp.io FTP server.
//
package ftpd

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"net"
	"os"
	"path/filepath"
	"strconv"

	"goftp.io/server/v2"
	"github.com/spf13/cobra"

	"go.pberndt.com/iwebd/util"
)

// Authentication scheme that accepts each user/password combination
type zeroAuth struct{}
func (i *zeroAuth) CheckPasswd(ctx *server.Context, u string, p string) (bool, error) {
	return true, nil
}

// Write cert as cert.pem and key.pem to a new temporary directory, and
// return its name.
func writeKeyPair(cert tls.Certificate) (string, error) {
	key, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	if err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp("", "iwebd-ftp")
	if err != nil {
		return "", err
	}
	certPem := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]})
	keyPem := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key})
	if err = os.WriteFile(filepath.Join(dir, "cert.pem"), certPem, 0600); err == nil {
		err = os.WriteFile(filepath.Join(dir, "key.pem"), keyPem, 0600)
	}
	if err != nil {
		os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

// Launch a FTP server
func Serve(cmd *cobra.Command, args []string) {
	// Generate Listener
	addr, _ := cmd.Flags().GetString("addr")
	listener, err := util.GenListener(addr, 21)
	if err != nil {
		util.Log.Error("Failed to serve ftp: %v", err)
		return
	}
	host, portStr, _ := net.SplitHostPort(listener.Addr().String())
	port, _ := strconv.Atoi(portStr)

	util.Log.Info("%s server starting", "ftp")
	util.ShowInterfaces(listener.Addr())

	// Define FTP server
	auth, _ := cmd.Flags().Lookup("auth").Value.(*util.UserPass);
	readOnly, _ := cmd.Flags().GetBool("read-only")
	var driver server.Driver
	if readOnly {
		driver, err = newReadOnlyDriver("./")
	} else {
		driver, err = newFileDriver("./")
	}
	if err != nil {
		util.Log.Error("Failed to serve ftp: %v", err)
		return
	}

	var serverAuth server.Auth
	if auth.IsSet() {
		serverAuth = &server.SimpleAuth{Name: auth.User(), Password: auth.Password()}
	} else {
		serverAuth = &zeroAuth{}
	}

	opt := &server.Options{
		Name:     "iwebd",
		Driver:   driver,
		Hostname: host,
		Port:     port,
		Auth:   serverAuth,
		Perm:   newFsPerm("./"),
		Logger: newLogger(),
		WelcomeMessage: "Welcome to iwebd powered by goftp.io",
	}

	// goftp only sets up TLS when it opens the listener itself, from files
	useTls, _ := cmd.Flags().GetBool("tls")
	if useTls {
		dir, err := writeKeyPair(util.GenKeyPair())
		if err != nil {
			util.Log.Error("Failed to serve ftp: %v", err)
			return
		}
		defer os.RemoveAll(dir)
		opt.TLS = true
		opt.ExplicitFTPS = true
		opt.CertFile = filepath.Join(dir, "cert.pem")
		opt.KeyFile = filepath.Join(dir, "key.pem")
	}

	s, err := server.NewServer(opt)
	if err != nil {
		util.Log.Error("Failed to serve ftp: %v", err)
		return
	}

	// Announce via Bonjour
	if b, _ := cmd.Flags().GetBool("bonjour"); b {
		sq := util.RegisterBonjour("_ftp._tcp", []string{}, listener.Addr())
		defer sq.Shutdown()
	}

	// Run server
	quitNotifier := make(chan int)
	go func() {
		if useTls {
			listener.Close()
			err = s.ListenAndServe()
		} else {
			err = s.Serve(listener)
		}
		if err != nil && err != server.ErrServerClosed {
			util.Log.Error("Failed to serve ftp: %v", err)
		}
		quitNotifier <- 0;
	}()

	util.WaitToQuit(quitNotifier)

	s.Shutdown()
}
