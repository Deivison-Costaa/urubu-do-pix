# Política de autorização da borda do Urubu do Pix (Envoy ext_authz -> OPA).
#
# O Envoy já validou a assinatura, o emissor e a validade do JWT (filtro
# jwt_authn) e já pôs o cabeçalho x-user antes de consultar esta política.
# Aqui decidimos se ESTE chamador pode fazer ESTA chamada:
#
#   1. o caminho é /psp-(a|b|c)/v1/... e nunca passa por /internal/;
#   2. o método é GET ou POST;
#   3. o token (Bearer) tem o papel de realm "cliente";
#   4. a claim "ispb" do token é a do PSP do caminho (cliente do banco B não
#      opera no banco A);
#   5. o cabeçalho x-user é igual a preferred_username do token (defesa em
#      profundidade contra cabeçalho forjado).
#
# A regra consultada pelo plugin é envoy/authz/allow. Ela devolve um objeto
# no formato do plugin (allowed, http_status, body, headers): liberado
# -> {"allowed": true}; negado -> 403 com corpo
# {"error":{"code":"FORBIDDEN","message":"..."}} (contracts.ErrorBody).
package envoy.authz

# Falha fechada: se nada abaixo produzir uma resposta, nega.
default allow := false

allow := {"allowed": true} if authorized

allow := {
	"allowed": false,
	"http_status": 403,
	"body": denial_body,
	"headers": {"content-type": "application/json"},
} if not authorized

# ---------------------------------------------------------------- entrada

http := input.attributes.request.http

# slug do PSP -> ISPB (docs/arquitetura/contratos.md, seção 3)
ispb_by_slug := {
	"a": "00000001",
	"b": "00000002",
	"c": "00000003",
}

allowed_methods := {"GET", "POST"}

# Caminho sem query string, decodificado (%2F, %2e...) e em minúsculas, para
# que nenhuma codificação esconda "/internal/". Percent-encoding inválido
# deixa a regra indefinida e, portanto, nega.
path := lower(urlquery.decode(split(http.path, "?")[0]))

# ---------------------------------------------------------------- regras

authorized if {
	path_allowed
	method_allowed
	has_role_cliente
	ispb_matches_path
	user_header_matches_token
}

# 1. caminho: /psp-(a|b|c)/v1/... sem /internal/ e sem segmentos ".."
path_allowed if {
	path_slug
	not contains(path, "/internal/")
	not endswith(path, "/internal")
	not contains(path, "/../")
	not endswith(path, "/..")
}

path_slug := slug if {
	matches := regex.find_all_string_submatch_n(`^/psp-(a|b|c)/v1/`, path, 1)
	slug := matches[0][1]
}

# 2. método
method_allowed if http.method in allowed_methods

# 3. papel de realm "cliente" (realm_access.roles)
has_role_cliente if "cliente" in claims.realm_access.roles

# 4. o ISPB do token é o do PSP do caminho
ispb_matches_path if {
	claims.ispb == ispb_by_slug[path_slug]
}

# 5. x-user (posto pelo Envoy a partir do token) == preferred_username do token
user_header_matches_token if {
	claims.preferred_username != ""
	http.headers["x-user"] == claims.preferred_username
}

# ---------------------------------------------------------------- token

# O Envoy já validou a assinatura; aqui só decodificamos o payload.
bearer_token := token if {
	header := http.headers.authorization
	startswith(lower(header), "bearer ")
	token := trim_space(substring(header, 7, -1))
	token != ""
}

claims := payload if {
	[_, payload, _] := io.jwt.decode(bearer_token)
}

# ---------------------------------------------------------------- negação

# Motivo devolvido ao cliente: o primeiro requisito que falhou.
deny_reason := "path not allowed" if {
	not path_allowed
} else := "method not allowed" if {
	not method_allowed
} else := "bearer token required" if {
	not claims
} else := "role cliente required" if {
	not has_role_cliente
} else := "token ispb does not match the target psp" if {
	not ispb_matches_path
} else := "x-user does not match the token subject" if {
	not user_header_matches_token
} else := "forbidden"

denial_body := json.marshal({"error": {
	"code": "FORBIDDEN",
	"message": deny_reason,
}})
