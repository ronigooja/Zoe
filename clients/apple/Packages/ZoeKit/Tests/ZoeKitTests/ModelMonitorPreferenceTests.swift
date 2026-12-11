#if os(macOS)
import Foundation
import XCTest
@testable import ZoeUI

@MainActor final class ModelMonitorPreferenceTests: XCTestCase {
    func testDefaultAndPersistence() {
        let name = UUID().uuidString
        let defaults = UserDefaults(suiteName: name)!
        defer { defaults.removePersistentDomain(forName: name) }
        let model = ZoeAppModel(defaults: defaults)
        XCTAssertFalse(model.modelMonitorEnabled)
        model.setModelMonitorEnabled(true)
        XCTAssertTrue(ZoeAppModel(defaults: defaults).modelMonitorEnabled)
        model.setModelMonitorEnabled(false)
        XCTAssertFalse(ZoeAppModel(defaults: defaults).modelMonitorEnabled)
    }
}
#endif
