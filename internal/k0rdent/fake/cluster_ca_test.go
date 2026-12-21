package fake

import "testing"

func TestClusterEndpointCAReflectsControlPlaneKindAndAvailability(t *testing.T) {
	const caPEM = "-----BEGIN CERTIFICATE-----\nZmFrZS1jbHVzdGVyLUNBCg==\n-----END CERTIFICATE-----\n"
	s := newState()
	s.clusterAPI = &clusterAPI{caPEM: []byte(caPEM)}
	standalone := standaloneControlPlane
	c := &cluster{
		state:       "active",
		standalone:  true,
		displayName: &standalone,
		clusterType: inferenceRef + "/versions/" + inferenceV2,
	}

	body := s.clusterBody("r", c, true)
	controlPlane := object(t, body["controlPlane"])
	endpoint := object(t, controlPlane["endpoint"])
	if endpoint["caCertificate"] != caPEM {
		t.Errorf("standalone CA = %v, want the PEM bundle", endpoint["caCertificate"])
	}
	if _, ok := controlPlane["hosted"]; ok {
		t.Error("standalone cluster reports a hosted control plane")
	}

	c.displayName = nil
	controlPlane = object(t, s.clusterBody("r", c, true)["controlPlane"])
	if _, ok := controlPlane["hosted"]; ok {
		t.Error("renaming a standalone cluster changed its control-plane kind")
	}
	if got := object(t, controlPlane["endpoint"])["caCertificate"]; got != caPEM {
		t.Errorf("renamed standalone CA = %v, want the PEM bundle", got)
	}

	c.standalone = false
	controlPlane = object(t, s.clusterBody("r", c, true)["controlPlane"])
	if _, ok := object(t, controlPlane["endpoint"])["caCertificate"]; ok {
		t.Error("hosted control plane reports a CA")
	}

	c.standalone = true
	c.displayName = &standalone
	c.state = "creating"
	if _, ok := s.clusterBody("r", c, true)["controlPlane"]; ok {
		t.Error("creating cluster reports an endpoint or CA")
	}

	c.state = "active"
	c.endpointHeld = true
	if _, ok := s.clusterBody("r", c, true)["controlPlane"]; ok {
		t.Error("withheld endpoint reports a CA")
	}
}
