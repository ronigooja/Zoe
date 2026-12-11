import Foundation

func uiText(_ key: String) -> String { NSLocalizedString(key, bundle: .module, comment: "") }

func uiFormat(_ key: String, _ arguments: CVarArg...) -> String {
    String(format: uiText(key), locale: Locale.current, arguments: arguments)
}

func modelMonitorIncompleteReasonNames(_ reasons: [String]) -> [String] {
    reasons.compactMap { code in
        switch code {
        case "source_unavailable": return uiText("source unavailable")
        case "unsupported_structure": return uiText("unsupported structure")
        case "opaque_reasoning": return uiText("opaque reasoning")
        case "previous_context_reference": return uiText("previous context reference")
        case "attachment_unavailable": return uiText("attachment unavailable")
        case "attachment_omitted": return uiText("attachment omitted")
        case "unfinished_content": return uiText("unfinished content")
        case "attachment_rejected": return uiText("attachment rejected")
        default: return nil
        }
    }
}
