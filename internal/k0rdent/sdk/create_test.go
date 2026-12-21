package sdk_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/fakeserver"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk/recovery"
)

func TestCreateOrAdoptChecksScopeAndTagAgainstFake(t *testing.T) {
	t.Parallel()
	client := startSDKFake(t)
	const region, token = "us-texas-1", "sdk-network-test-token"
	key := recovery.CreateKey{ID: recovery.DeriveCreateID("demo", region, recovery.KindNetwork, token), Token: token, Derived: true}
	first := applyNetworkCreate(t, client, region, "demo", key, false)
	if first.err != nil || first.receipt.Adopted || first.posts != 1 || first.reads != 0 || first.receipt.Identity.UID == "" {
		t.Fatalf("first create did not return the newly created network: %+v", first)
	}
	for _, tc := range []struct {
		lookupFirst bool
		wantPosts   int
	}{{false, 1}, {true, 0}} {
		retry := applyNetworkCreate(t, client, region, "demo", key, tc.lookupFirst)
		if retry.err != nil || !retry.receipt.Adopted || retry.posts != tc.wantPosts || retry.reads != 1 || retry.receipt.Identity != first.receipt.Identity {
			t.Errorf("retry with lookupFirst %t did not recover the original network: %+v", tc.lookupFirst, retry)
		}
	}
	wrong := key
	wrong.Token = "sdk-network-mismatched-token"
	refused := applyNetworkCreate(t, client, region, "demo", wrong, false)
	var ownership *recovery.OwnershipError
	if !errors.As(refused.err, &ownership) || ownership.ID != key.ID || refused.posts != 1 || refused.reads != 1 || refused.receipt.Adopted {
		t.Fatalf("wrong create proof did not produce an ownership error: %+v", refused)
	}
	if strings.Contains(refused.err.Error(), key.Token) || strings.Contains(refused.err.Error(), wrong.Token) {
		t.Error("the ownership error exposed a token")
	}

	otherKey := key
	otherKey.ID = recovery.DeriveCreateID("example", region, recovery.KindNetwork, token)
	other := applyNetworkCreate(t, client, region, "example", otherKey, true)
	if other.err != nil || other.receipt.Adopted || other.posts != 1 || other.reads != 1 ||
		other.receipt.Identity.ID == first.receipt.Identity.ID || other.receipt.Identity.UID == first.receipt.Identity.UID {
		t.Errorf("the same token in a different project did not create a separate network: %+v", other)
	}
}

func TestCreateOrAdoptPreservesNonConflictAPIError(t *testing.T) {
	t.Parallel()
	denied := &k0rdent.APIError{StatusCode: http.StatusForbidden, Status: "403 Forbidden"}
	_, err := recovery.CreateOrAdopt(t.Context(), recovery.CreateKey{ID: "create-id"}, false,
		func(context.Context) (string, recovery.CreateIdentity, int, error) {
			return "", recovery.CreateIdentity{}, http.StatusForbidden, denied
		}, func(context.Context, string) (recovery.CreateLookup[string], error) {
			t.Fatal("a 403 should not start create recovery")
			return recovery.CreateLookup[string]{}, nil
		})
	var apiError *k0rdent.APIError
	if !errors.As(err, &apiError) || apiError != denied {
		t.Errorf("create failure lost the original API error: %v", err)
	}
}

type networkCreateResult struct {
	receipt      recovery.CreateReceipt[k0rdent.NetworkEVPN]
	posts, reads int
	err          error
}

func applyNetworkCreate(t *testing.T, client *k0rdent.ClientWithResponses, region, project string, key recovery.CreateKey, lookupFirst bool) networkCreateResult {
	t.Helper()
	wire := k0rdent.NetworkCreateRequestEVPN{Id: &key.ID, Type: k0rdent.NetworkCreateRequestEVPNTypeEvpn,
		Tags: &map[string]string{recovery.CreateTokenTag: key.Token}}
	wire.Evpn.Type = k0rdent.NetworkCreateRequestEVPNEvpnTypeL3vpn
	var body k0rdent.NetworkCreateRequest
	if err := body.FromNetworkCreateRequestEVPN(wire); err != nil {
		t.Fatal(err)
	}
	var result networkCreateResult
	result.receipt, result.err = recovery.CreateOrAdopt(t.Context(), key, lookupFirst,
		func(ctx context.Context) (k0rdent.NetworkEVPN, recovery.CreateIdentity, int, error) {
			result.posts++
			r, err := client.CreateNetworkWithResponse(ctx, region, project, body)
			if err != nil {
				return k0rdent.NetworkEVPN{}, recovery.CreateIdentity{}, 0, err
			}
			if err = k0rdent.CheckResponse(r.HTTPResponse, r.Body); err != nil {
				return k0rdent.NetworkEVPN{}, recovery.CreateIdentity{}, r.StatusCode(), err
			}
			network, identity, err := typedNetwork(r.JSON201)
			return network, identity, r.StatusCode(), err
		}, func(ctx context.Context, id string) (recovery.CreateLookup[k0rdent.NetworkEVPN], error) {
			result.reads++
			return lookupTestNetwork(ctx, client, region, project, id)
		})
	return result
}

func lookupTestNetwork(ctx context.Context, client *k0rdent.ClientWithResponses, region, project, id string) (recovery.CreateLookup[k0rdent.NetworkEVPN], error) {
	var result recovery.CreateLookup[k0rdent.NetworkEVPN]
	r, err := client.GetNetworkWithResponse(ctx, region, project, id)
	if err != nil {
		return result, err
	}
	if r.StatusCode() == http.StatusNotFound {
		return result, nil
	}
	if err := k0rdent.CheckResponse(r.HTTPResponse, r.Body); err != nil {
		return result, err
	}
	result.Object, result.Identity, err = typedNetwork(r.JSON200)
	result.Found = err == nil
	return result, err
}

func typedNetwork(got *k0rdent.Network) (k0rdent.NetworkEVPN, recovery.CreateIdentity, error) {
	if got == nil {
		return k0rdent.NetworkEVPN{}, recovery.CreateIdentity{}, errors.New("the fake returned no network body")
	}
	network, err := got.AsNetworkEVPN()
	var identity recovery.CreateIdentity
	if network.Id != nil {
		identity.ID = *network.Id
	}
	if network.Uid != nil {
		identity.UID = network.Uid.String()
	}
	if network.Tags != nil {
		identity.Token = (*network.Tags)[recovery.CreateTokenTag]
	}
	return network, identity, err
}

func startSDKFake(t *testing.T) *k0rdent.ClientWithResponses {
	t.Helper()
	dir := t.TempDir()
	bin, err := fakeserver.Build(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	fake, err := fakeserver.Start(fakeserver.Options{
		Bin: bin, SecretsFile: filepath.Join(dir, "creds"), URLFile: filepath.Join(dir, "url"),
		Log: io.Discard, Owned: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := fake.Kill(); err != nil {
			t.Error(err)
		}
	})
	cred := k0rdent.NewServiceAccountCredential(fake.Secrets["FAKE_CLIENT_ID"], fake.Secrets["FAKE_CLIENT_SECRET"], nil)
	client, err := k0rdent.New(fake.URL, k0rdent.WithCredential(cred))
	if err != nil {
		t.Fatal(err)
	}
	return client
}
