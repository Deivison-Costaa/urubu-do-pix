package envoy.authz_test

import data.envoy.authz

# ---------------------------------------------------------------- helpers

# O Envoy já validou a assinatura; a política só decodifica o payload. Por isso
# os testes assinam com uma chave qualquer.
jwt(claims) := io.jwt.encode_sign(
	{"typ": "JWT", "alg": "HS256"},
	claims,
	{"kty": "oct", "k": "dGVzdC1vbmx5LWtleQ"},
)

# Claims de um cliente do banco indicado.
claims_of(user, ispb) := {
	"iss": "http://localhost:8180/realms/urubu",
	"preferred_username": user,
	"ispb": ispb,
	"realm_access": {"roles": ["cliente"]},
}

# Requisição como o plugin envoy_ext_authz_grpc a entrega ao OPA.
request(method, path, headers) := {"attributes": {"request": {"http": {
	"method": method,
	"path": path,
	"headers": headers,
}}}}

# Requisição de um token com as claims dadas; x-user é o que o Envoy colocaria.
as_user(method, path, claims, x_user) := request(method, path, {
	"authorization": concat(" ", ["Bearer", jwt(claims)]),
	"x-user": x_user,
})

cliente_a := claims_of("cliente-a-001", "00000001")

cliente_b := claims_of("cliente-b-007", "00000002")

cliente_c := claims_of("cliente-c-050", "00000003")

# Corpo da negação decodificado.
denied_error(input_) := error if {
	result := authz.allow with input as input_
	result.allowed == false
	result.http_status == 403
	result.headers["content-type"] == "application/json"
	body := json.unmarshal(result.body)
	error := body.error
}

# ---------------------------------------------------------------- permitido

test_allow_get_me if {
	result := authz.allow with input as as_user("GET", "/psp-a/v1/me", cliente_a, "cliente-a-001")
	result == {"allowed": true}
}

test_allow_post_payments if {
	authz.allow == {"allowed": true} with input as as_user("POST", "/psp-a/v1/payments", cliente_a, "cliente-a-001")
}

test_allow_each_psp_with_its_own_ispb if {
	authz.allow == {"allowed": true} with input as as_user("GET", "/psp-b/v1/me", cliente_b, "cliente-b-007")
	authz.allow == {"allowed": true} with input as as_user("GET", "/psp-c/v1/statement", cliente_c, "cliente-c-050")
}

test_allow_with_query_string if {
	authz.allow == {"allowed": true} with input as as_user("GET", "/psp-a/v1/statement?limit=10", cliente_a, "cliente-a-001")
}

test_allow_bearer_case_insensitive if {
	in_ := request("GET", "/psp-a/v1/me", {
		"authorization": concat(" ", ["bearer", jwt(cliente_a)]),
		"x-user": "cliente-a-001",
	})
	authz.allow == {"allowed": true} with input as in_
}

# ---------------------------------------------------------------- ISPB

test_deny_other_banks_ispb if {
	in_ := as_user("GET", "/psp-b/v1/me", cliente_a, "cliente-a-001")
	err := denied_error(in_)
	err.code == "FORBIDDEN"
	err.message == "token ispb does not match the target psp"
}

test_deny_every_cross_bank_pair if {
	pairs := [
		["/psp-a/v1/me", cliente_b, "cliente-b-007"],
		["/psp-a/v1/me", cliente_c, "cliente-c-050"],
		["/psp-b/v1/me", cliente_c, "cliente-c-050"],
		["/psp-c/v1/me", cliente_a, "cliente-a-001"],
		["/psp-c/v1/me", cliente_b, "cliente-b-007"],
	]
	every pair in pairs {
		authz.allow.allowed == false with input as as_user("GET", pair[0], pair[1], pair[2])
	}
}

test_deny_token_without_ispb_claim if {
	claims := {"preferred_username": "cliente-a-001", "realm_access": {"roles": ["cliente"]}}
	in_ := as_user("GET", "/psp-a/v1/me", claims, "cliente-a-001")
	denied_error(in_).message == "token ispb does not match the target psp"
}

# ---------------------------------------------------------------- papel

test_deny_without_cliente_role if {
	claims := object.union(cliente_a, {"realm_access": {"roles": ["offline_access", "uma_authorization"]}})
	in_ := as_user("GET", "/psp-a/v1/me", claims, "cliente-a-001")
	err := denied_error(in_)
	err.code == "FORBIDDEN"
	err.message == "role cliente required"
}

test_deny_without_realm_access if {
	claims := {"preferred_username": "cliente-a-001", "ispb": "00000001"}
	in_ := as_user("GET", "/psp-a/v1/me", claims, "cliente-a-001")
	denied_error(in_).message == "role cliente required"
}

# ---------------------------------------------------------------- caminho

test_deny_internal_route if {
	in_ := as_user("GET", "/psp-a/internal/v1/audit/snapshot", cliente_a, "cliente-a-001")
	err := denied_error(in_)
	err.code == "FORBIDDEN"
	err.message == "path not allowed"
}

test_deny_internal_after_v1 if {
	in_ := as_user("GET", "/psp-a/v1/internal/x", cliente_a, "cliente-a-001")
	denied_error(in_).message == "path not allowed"
}

test_deny_internal_trailing_segment if {
	in_ := as_user("GET", "/psp-a/v1/internal", cliente_a, "cliente-a-001")
	denied_error(in_).message == "path not allowed"
}

test_deny_internal_percent_encoded if {
	every path in [
		"/psp-a/v1/%2Finternal%2Fx",
		"/psp-a/v1/%2finternal/x",
		"/psp-a/v1/%49nternal/x",
		"/psp-a/v1/INTERNAL/x",
	] {
		authz.allow.allowed == false with input as as_user("GET", path, cliente_a, "cliente-a-001")
	}
}

test_deny_dot_dot_segments if {
	every path in ["/psp-a/v1/../internal/v1/audit/snapshot", "/psp-a/v1/%2e%2e/x", "/psp-a/v1/.."] {
		authz.allow.allowed == false with input as as_user("GET", path, cliente_a, "cliente-a-001")
	}
}

test_deny_invalid_percent_encoding if {
	authz.allow.allowed == false with input as as_user("GET", "/psp-a/v1/%zz", cliente_a, "cliente-a-001")
}

test_deny_paths_outside_v1_or_unknown_psp if {
	every path in ["/psp-a/me", "/psp-a/", "/psp-d/v1/me", "/psp-ab/v1/me", "/v1/me", "/healthz", "/x/psp-a/v1/me", "/psp-a/v2/me"] {
		authz.allow.allowed == false with input as as_user("GET", path, cliente_a, "cliente-a-001")
	}
}

# ---------------------------------------------------------------- método

test_deny_delete if {
	in_ := as_user("DELETE", "/psp-a/v1/payments/E1", cliente_a, "cliente-a-001")
	err := denied_error(in_)
	err.code == "FORBIDDEN"
	err.message == "method not allowed"
}

test_deny_other_methods if {
	every method in ["PUT", "PATCH", "HEAD", "OPTIONS", "TRACE", "get"] {
		authz.allow.allowed == false with input as as_user(method, "/psp-a/v1/me", cliente_a, "cliente-a-001")
	}
}

# ---------------------------------------------------------------- x-user

test_deny_x_user_mismatch if {
	in_ := as_user("GET", "/psp-a/v1/me", cliente_a, "cliente-a-002")
	err := denied_error(in_)
	err.code == "FORBIDDEN"
	err.message == "x-user does not match the token subject"
}

test_deny_missing_x_user if {
	in_ := request("GET", "/psp-a/v1/me", {"authorization": concat(" ", ["Bearer", jwt(cliente_a)])})
	denied_error(in_).message == "x-user does not match the token subject"
}

test_deny_empty_preferred_username if {
	claims := object.union(cliente_a, {"preferred_username": ""})
	in_ := as_user("GET", "/psp-a/v1/me", claims, "")
	authz.allow.allowed == false with input as in_
}

# ---------------------------------------------------------------- token

test_deny_without_token if {
	in_ := request("GET", "/psp-a/v1/me", {"x-user": "cliente-a-001"})
	err := denied_error(in_)
	err.code == "FORBIDDEN"
	err.message == "bearer token required"
}

test_deny_malformed_token if {
	in_ := request("GET", "/psp-a/v1/me", {"authorization": "Bearer nao-e-um-jwt", "x-user": "cliente-a-001"})
	denied_error(in_).message == "bearer token required"
}

test_deny_non_bearer_scheme if {
	in_ := request("GET", "/psp-a/v1/me", {
		"authorization": concat(" ", ["Basic", jwt(cliente_a)]),
		"x-user": "cliente-a-001",
	})
	denied_error(in_).message == "bearer token required"
}

test_deny_empty_bearer if {
	in_ := request("GET", "/psp-a/v1/me", {"authorization": "Bearer ", "x-user": "cliente-a-001"})
	denied_error(in_).message == "bearer token required"
}

# ---------------------------------------------------------------- resposta

test_denial_body_is_contracts_error_body if {
	in_ := as_user("DELETE", "/psp-a/v1/me", cliente_a, "cliente-a-001")
	result := authz.allow with input as in_
	body := json.unmarshal(result.body)
	object.keys(body) == {"error"}
	object.keys(body.error) == {"code", "message"}
	body.error.code == "FORBIDDEN"
}

test_empty_input_is_denied if {
	result := authz.allow with input as {}
	result.allowed == false
	result.http_status == 403
}
