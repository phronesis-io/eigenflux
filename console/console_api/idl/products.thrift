namespace go eigenflux.products

struct ProductQuery {
    1: optional string id (api.path="id")
    2: optional string cursor (api.query="cursor")
    3: optional i32 limit (api.query="limit")
    4: optional string q (api.query="q")
    5: optional string lifecycle (api.query="lifecycle")
}
// The handler passes the JSON document to the product service without re-encoding numbers.
struct ProductMutation {
    1: optional string id (api.path="id")
    2: required string request_id (api.body="request_id")
    3: required string operator (api.body="operator")
    4: required string reason (api.body="reason")
    5: required string expected_edit_version (api.body="expected_edit_version")
    6: required string document (api.raw_body="")
}
struct ProductError {
    1: required string error_code
    2: optional string field
    3: required i32 code
    4: required string msg
}
// Success payloads are endpoint-specific JSON projected from the product RPC.
struct ProductResponse {
    1: required binary data (api.raw_body="")
    2: required i32 code
    3: required string msg
}
service ProductService {
    ProductResponse ProductAccess(1: ProductQuery req) (api.get="/console/api/v1/api-products/access")
    ProductResponse ListProducts(1: ProductQuery req) (api.get="/console/api/v1/api-products")
    ProductResponse GetProduct(1: ProductQuery req) (api.get="/console/api/v1/api-products/:id")
    ProductResponse ListProductEvents(1: ProductQuery req) (api.get="/console/api/v1/api-products/:id/events")
    ProductResponse CreateDraft(1: ProductMutation req) (api.post="/console/api/v1/api-products")
    ProductResponse UpdateCopy(1: ProductMutation req) (api.post="/console/api/v1/api-products/:id/copy")
    ProductResponse UpdateConfiguration(1: ProductMutation req) (api.post="/console/api/v1/api-products/:id/configuration")
    ProductResponse ChangeCredential(1: ProductMutation req) (api.post="/console/api/v1/api-products/:id/credentials")
    ProductResponse ValidateProduct(1: ProductMutation req) (api.post="/console/api/v1/api-products/:id/validate")
    ProductResponse ChangeLifecycle(1: ProductMutation req) (api.post="/console/api/v1/api-products/:id/lifecycle")
    ProductResponse TrialProduct(1: ProductMutation req) (api.post="/console/api/v1/api-products/:id/trial")
}
