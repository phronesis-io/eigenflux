// Wire-compatible projection of eigenflux-commission/idl/apiproduct.thrift.
namespace go eigenflux.apiproduct

struct ProductBaseResp {
    1: required i32 code
    2: required string msg
    3: optional string error_code
}
struct AdminResponse {
    1: optional string result_json
    255: required ProductBaseResp base_resp
}
struct ConsoleRequest {
    1: required i64 product_id
    2: required string operator
    3: required string reason
    4: required string document
    5: required string request_id
    6: required i64 expected_edit_version
}
service APIProductService {
    AdminResponse ListProducts(1: ConsoleRequest req)
    AdminResponse GetProduct(1: ConsoleRequest req)
    AdminResponse ListProductEvents(1: ConsoleRequest req)
    AdminResponse CreateDraft(1: ConsoleRequest req)
    AdminResponse UpdateCopy(1: ConsoleRequest req)
    AdminResponse UpdateConfiguration(1: ConsoleRequest req)
    AdminResponse ChangeCredential(1: ConsoleRequest req)
    AdminResponse ValidateProduct(1: ConsoleRequest req)
    AdminResponse ChangeLifecycle(1: ConsoleRequest req)
    AdminResponse TrialProduct(1: ConsoleRequest req)
}
