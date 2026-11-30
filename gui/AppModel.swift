import Foundation

#if canImport(AppKit)
  import AppKit
#endif

@MainActor
final class AppModel: ObservableObject {
  @Published private(set) var devices: [SimulatorDevice] = []
  @Published private(set) var categories: [SlimCategory] = []
  @Published private(set) var diskCleanupCategories: [DiskCleanupCategory] = []
  @Published private(set) var diskCleanupPlans: [String: SimulatorDiskCleanupPlan] = [:]
  @Published private(set) var measurements: [String: SimulatorMeasurement] = [:]
  @Published private(set) var screenshots: [String: NSImage] = [:]
  @Published private(set) var diskSizes: [String: SimulatorDiskMeasurement] = [:]
  @Published private(set) var diskSizeLoadingUDIDs: Set<String> = []
  @Published private(set) var activeOperations: [String: String] = [:]
  @Published private(set) var activity: [ActivityEntry] = []
  @Published private(set) var isRefreshing = false
  @Published private(set) var batchProgress: BatchProgress?
  @Published private(set) var lastUpdated: Date?
  @Published var selectedUDIDs: Set<String> = []
  @Published var keptCategoryIDs: Set<String> = []
  @Published var keptServiceLabels: Set<String> = []
  @Published var selectedDiskCleanupCategoryIDs: Set<String> = []
  @Published var preserveBootState = true
  @Published var presentedError: PresentedError?

  private let backend: SimSlimBackend?
  private var hasLoaded = false
  private var lastKnownDisabled: [String: Int]
  private var diskSizeTask: Task<Void, Never>?
  private var diskReloadRequested = false
  private var refreshRequested = false
  private var refreshRequestedWithCategories = false
  private static let stateCacheKey = "lastKnownManagedDisabled"

  init() {
    lastKnownDisabled =
      UserDefaults.standard
      .dictionary(forKey: Self.stateCacheKey)?
      .compactMapValues { ($0 as? NSNumber)?.intValue } ?? [:]

    do {
      backend = try SimSlimBackend()
    } catch {
      backend = nil
      presentedError = PresentedError(message: error.localizedDescription)
    }
  }

  /// True while anything at all is in flight. Controls that edit the shared
  /// profile or reload the whole table use this; controls that act on
  /// simulators use the per-device form below, so work on one simulator never
  /// disables the controls for another.
  var isBusy: Bool {
    isRefreshing || batchProgress != nil || !activeOperations.isEmpty
  }

  /// A simulator is busy once an operation has reserved it. Batches reserve
  /// every device they will touch before the first one starts, so a reservation
  /// is a reliable answer even for a device still queued behind others.
  func isBusy(_ device: SimulatorDevice) -> Bool {
    isRefreshing || activeOperations[device.udid] != nil
  }

  func isBusy(_ devices: [SimulatorDevice]) -> Bool {
    isRefreshing || devices.contains { activeOperations[$0.udid] != nil }
  }

  var isSelectionBusy: Bool { isBusy(selectedDevices) }

  /// A batch owns the single progress banner, so only one runs at a time.
  /// Controls that start one gate on this as well as on their own devices;
  /// per-device actions (boot, rename, measure) do not, and stay live.
  var isBatchRunning: Bool { batchProgress != nil }

  var canStartBatchOnSelection: Bool { !isBatchRunning && !isSelectionBusy }

  /// How many simulators a batch reconfigures at once. Each one drives a
  /// `simslim` subprocess that boots and reboots a simulator, so a small
  /// window overlaps the waiting without overloading CoreSimulator.
  private static let heavyOperationLimit = 2

  /// Labels kept enabled by a kept category or an individual keep. Categories
  /// may share labels, so a shared label is kept when any of its categories is.
  var effectiveKeptLabels: Set<String> {
    categories.reduce(into: keptServiceLabels) { kept, category in
      if categoryIsKept(category) { kept.formUnion(category.labels) }
    }
  }

  var disabledDaemonCount: Int {
    let allLabels = categories.reduce(into: Set<String>()) { $0.formUnion($1.labels) }
    return allLabels.subtracting(effectiveKeptLabels).count
  }

  func disabledDaemonCount(for device: SimulatorDevice) -> Int {
    let allLabels = categories.reduce(into: Set<String>()) { $0.formUnion($1.labels) }
    var disabled = allLabels.subtracting(effectiveKeptLabels)
    // Keep in sync with Profile.DesiredForDevice: watchOS re-enables homed, and
    // visionOS needs mobileassetd for its surroundings.
    if device.platform == "watchOS" { disabled.remove("com.apple.homed") }
    if device.platform == "visionOS" { disabled.remove("com.apple.mobileassetd") }
    return disabled.count
  }

  var bootedCount: Int { devices.filter(\.isBooted).count }
  var selectionCount: Int { selectedUDIDs.count }

  var selectedDevices: [SimulatorDevice] {
    devices.filter { selectedUDIDs.contains($0.udid) }
  }

  var diskAnalysisCoversSelection: Bool {
    diskAnalysisCovers(selectedDevices)
  }

  var isAnalyzingDisk: Bool {
    batchProgress?.action == "Analyzing"
  }

  var selectedDiskCleanupBytes: Int64 {
    diskCleanupBytes(for: selectedDevices, categoryIDs: selectedDiskCleanupCategoryIDs)
  }

  var diskStorageRows: [SimulatorDiskStorageMeasurement] {
    guard let device = selectedDevices.first else { return [] }
    return diskCleanupPlans[device.udid]?.storage ?? []
  }

  var canCleanDiskSelection: Bool {
    canCleanDisk(selectedDevices)
  }

  func diskAnalysisCovers(_ devices: [SimulatorDevice]) -> Bool {
    !devices.isEmpty && devices.allSatisfy { diskCleanupPlans[$0.udid] != nil }
  }

  func canCleanDisk(_ devices: [SimulatorDevice]) -> Bool {
    let cleanableIDs = Set(diskCleanupCategories.filter(\.canClean).map(\.id))
    let selectedIDs = selectedDiskCleanupCategoryIDs.intersection(cleanableIDs)
    return diskAnalysisCovers(devices)
      && !selectedIDs.isEmpty
      && diskCleanupBytes(for: devices, categoryIDs: selectedIDs) > 0
  }

  func load() async {
    guard !hasLoaded else { return }
    hasLoaded = true
    await refresh(includeCategories: true)
  }

  func refresh(includeCategories: Bool = false) async {
    guard let backend else { return }
    // A refresh already under way may have read the device list before the
    // caller's work landed, so remember the request and re-run rather than
    // dropping it — otherwise a concurrent operation's row stays stale.
    guard !isRefreshing else {
      refreshRequested = true
      refreshRequestedWithCategories = refreshRequestedWithCategories || includeCategories
      return
    }
    isRefreshing = true
    defer {
      isRefreshing = false
      if refreshRequested {
        refreshRequested = false
        let withCategories = refreshRequestedWithCategories
        refreshRequestedWithCategories = false
        Task { await self.refresh(includeCategories: withCategories) }
      }
    }

    do {
      if includeCategories || categories.isEmpty || diskCleanupCategories.isEmpty {
        async let newDevices = backend.devices()
        async let newCategories = backend.categories()
        async let newDiskCleanupCategories = backend.diskCleanupCategories()
        let loaded = try await (newDevices, newCategories, newDiskCleanupCategories)
        devices = loaded.0
        categories = loaded.1
        let shouldSelectDefaults = diskCleanupCategories.isEmpty
        diskCleanupCategories = loaded.2
        if shouldSelectDefaults {
          selectedDiskCleanupCategoryIDs = Set(
            diskCleanupCategories
              .filter { $0.defaultSelected && $0.canClean }
              .map(\.id)
          )
        }
      } else {
        devices = try await backend.devices()
      }

      let available = Set(devices.map(\.udid))
      selectedUDIDs.formIntersection(available)
      diskCleanupPlans = diskCleanupPlans.filter { available.contains($0.key) }
      updateMeasurementsFromDevices()
      updateStateCacheFromLiveDevices()
      lastUpdated = Date()
      scheduleDiskSizeRefresh(for: devices)
    } catch {
      recordFailure("Refresh failed: \(error.localizedDescription)", present: true)
    }
  }

  func slimState(for device: SimulatorDevice) -> ServiceSlimState {
    let cachedOrLiveDisabled = device.managedDisabled ?? lastKnownDisabled[device.udid]
    guard let cachedOrLiveDisabled else { return .unknown }
    // Profile updates can remove a daemon from the slimmable set. Clamp an
    // older shutdown-state cache to the current total until the device boots
    // and supplies a fresh live count.
    let disabled = min(max(cachedOrLiveDisabled, 0), device.managedTotal)
    switch disabled {
    case 0:
      return .stock
    case device.managedTotal:
      return .full(total: device.managedTotal)
    default:
      return .partial(disabled: disabled, total: device.managedTotal)
    }
  }

  func stateIsCached(for device: SimulatorDevice) -> Bool {
    device.managedDisabled == nil && lastKnownDisabled[device.udid] != nil
  }

  func diskSizeText(for device: SimulatorDevice, loadingText: String = "…") -> String {
    if let size = diskSizes[device.udid] {
      return size.sizeText
    }
    return diskSizeLoadingUDIDs.contains(device.udid) ? loadingText : "—"
  }

  func toggleSelection(_ udid: String) {
    if selectedUDIDs.contains(udid) {
      selectedUDIDs.remove(udid)
    } else {
      selectedUDIDs.insert(udid)
    }
  }

  func select(_ udids: Set<String>) {
    selectedUDIDs = udids
  }

  func clearSelection() {
    selectedUDIDs.removeAll()
  }

  func setCategory(_ category: SlimCategory, keptEnabled: Bool) {
    if keptEnabled {
      keptCategoryIDs.insert(category.id)
      keptServiceLabels.subtract(category.labels)
    } else {
      keptCategoryIDs.remove(category.id)
      keptServiceLabels.subtract(category.labels)
    }
  }

  func categoryIsKept(_ category: SlimCategory) -> Bool {
    keptCategoryIDs.contains(category.id)
      || category.labels.allSatisfy { keptServiceLabels.contains($0) }
  }

  func serviceIsKept(_ label: String) -> Bool {
    effectiveKeptLabels.contains(label)
  }

  func setService(_ label: String, in category: SlimCategory, keptEnabled: Bool) {
    guard category.labels.contains(label) else { return }

    if keptEnabled {
      keptServiceLabels.insert(label)
      if category.labels.allSatisfy({ keptServiceLabels.contains($0) }) {
        keptCategoryIDs.insert(category.id)
        keptServiceLabels.subtract(category.labels)
      }
      return
    }

    if keptCategoryIDs.remove(category.id) != nil {
      keptServiceLabels.formUnion(category.labels)
    }
    keptServiceLabels.remove(label)
  }

  func resetProfile() {
    keptCategoryIDs.removeAll()
    keptServiceLabels.removeAll()
  }

  /// The profile Apply would use, as a file `simslim on --profile` reads. A daemon
  /// a kept category already covers is not listed again in "keep".
  func profileFileData() throws -> Data {
    let covered = categories.filter { keptCategoryIDs.contains($0.id) }
      .reduce(into: Set<String>()) { $0.formUnion($1.labels) }
    let except = keptCategoryIDs.sorted()
    let keep = keptServiceLabels.subtracting(covered).sorted()
    guard !except.isEmpty || !keep.isEmpty else { return Data("{}\n".utf8) }

    let encoder = JSONEncoder()
    encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
    let profile = SlimProfileFile(
      except: except.isEmpty ? nil : except, keep: keep.isEmpty ? nil : keep)
    return try encoder.encode(profile) + Data("\n".utf8)
  }

  func exportProfile(to url: URL) {
    do {
      try profileFileData().write(to: url, options: .atomic)
      record(.success, "Exported the service profile to \(url.path)")
    } catch {
      recordFailure("Profile export failed: \(error.localizedDescription)", present: true)
    }
  }

  func setDiskCleanupCategory(_ category: DiskCleanupCategory, selected: Bool) {
    guard category.canClean else { return }
    if selected {
      selectedDiskCleanupCategoryIDs.insert(category.id)
    } else {
      selectedDiskCleanupCategoryIDs.remove(category.id)
    }
  }

  func diskCleanupBytes(for categoryID: String) -> Int64? {
    guard diskAnalysisCoversSelection else { return nil }
    return selectedDevices.reduce(0) {
      $0 + (diskCleanupPlans[$1.udid]?.bytes(for: categoryID) ?? 0)
    }
  }

  func diskCleanupSizeText(for categoryID: String) -> String {
    guard !selectedDevices.isEmpty else { return "—" }
    guard !isAnalyzingDisk else { return "Analyzing…" }
    guard let bytes = diskCleanupBytes(for: categoryID) else {
      return "Pending"
    }
    return ByteCountFormatter.string(fromByteCount: bytes, countStyle: .file)
  }

  func diskStorageSizeText(for storageID: String) -> String {
    guard diskAnalysisCoversSelection else { return isAnalyzingDisk ? "Analyzing…" : "Pending" }
    let bytes = selectedDevices.reduce(0) {
      $0 + (diskCleanupPlans[$1.udid]?.storageBytes(for: storageID) ?? 0)
    }
    return ByteCountFormatter.string(fromByteCount: bytes, countStyle: .file)
  }

  func selectedDiskCleanupSizeText() -> String {
    guard !selectedDevices.isEmpty else { return "No selection" }
    guard !isAnalyzingDisk else { return "Analyzing…" }
    guard diskAnalysisCoversSelection else { return "Pending" }
    return ByteCountFormatter.string(fromByteCount: selectedDiskCleanupBytes, countStyle: .file)
  }

  func analyzeDiskSelectionIfNeeded() async {
    let missing = selectedDevices.filter { diskCleanupPlans[$0.udid] == nil }
    guard !missing.isEmpty else { return }
    await analyzeDisk(devices: missing)
  }

  func analyzeDiskSelection() async {
    await analyzeDisk(devices: selectedDevices)
  }

  func cleanDisk(_ devices: [SimulatorDevice], categoryIDs: Set<String>) async {
    guard let backend, batchProgress == nil, !isBusy(devices), !devices.isEmpty else {
      return
    }
    let cleanableIDs = Set(diskCleanupCategories.filter(\.canClean).map(\.id))
    let selectedIDs = categoryIDs.intersection(cleanableIDs)
    guard !selectedIDs.isEmpty else { return }

    let failures = await runConcurrently(
      action: "Cleaning", devices: devices, reservation: "Waiting to start…"
    ) { [weak self] device in
      guard let self else { return false }
      self.setOperation("Cleaning disk data…", for: device.udid)
      self.record(.info, "Cleaning disk data from \(device.name)")
      do {
        let result = try await backend.cleanDisk(
          udid: device.udid,
          categoryIDs: selectedIDs,
          preserveBootState: self.preserveBootState
        )
        self.diskCleanupPlans.removeValue(forKey: device.udid)
        self.record(.success, "Cleaned \(device.name): reclaimed \(result.reclaimedText)")
        return true
      } catch {
        self.recordFailure(
          "Could not clean \(device.name): \(error.localizedDescription)", present: false)
        return false
      }
    }

    await refresh()
    finishBatch(action: "Disk cleanup", total: devices.count, failures: failures)
  }

  func measure(_ device: SimulatorDevice) async {
    guard let backend, device.isBooted, !isBusy(device) else { return }
    setOperation("Measuring memory…", for: device.udid)
    defer { clearOperation(for: device.udid) }

    do {
      let measurement = try await backend.measure(udid: device.udid)
      measurements[device.udid] = measurement
      record(
        .success,
        "Measured \(device.name): \(measurement.processes) processes, \(measurement.memoryText)")
    } catch {
      recordFailure(
        "Could not measure \(device.name): \(error.localizedDescription)", present: true)
    }
  }

  /// Returns the latest captured screen for a simulator, or nil when none has
  /// been captured (shutdown, or a capture that has not completed yet).
  func screenshot(for udid: String) -> NSImage? { screenshots[udid] }

  /// Captures a fresh screen for every booted simulator so the grid shows live
  /// previews, and drops images for simulators that are no longer booted.
  /// Failures are silent: a card with no image shows a placeholder rather than
  /// raising an error dialog, since the grid refreshes on a timer.
  func refreshScreenshots(for snapshot: [SimulatorDevice]) async {
    guard let backend else { return }
    let booted = snapshot.filter(\.isBooted)
    let directory = Self.screenshotDirectory
    let captured = await withTaskGroup(of: (String, NSImage?).self) { group -> [String: NSImage] in
      let limit = 4
      var iterator = booted.makeIterator()
      func startNext() {
        guard let device = iterator.next() else { return }
        let path = directory.appendingPathComponent("\(device.udid).png").path
        group.addTask {
          do {
            let result = try await backend.screenshot(udid: device.udid, to: path)
            return (device.udid, NSImage(contentsOfFile: result.path))
          } catch {
            return (device.udid, nil)
          }
        }
      }
      for _ in 0..<min(limit, booted.count) { startNext() }
      var images: [String: NSImage] = [:]
      for await (udid, image) in group {
        if let image { images[udid] = image }
        startNext()
      }
      return images
    }
    // Keep a previous frame for a device still capturing this pass, but discard
    // anything no longer booted so the grid never shows a stale, dead screen.
    let bootedUDIDs = Set(booted.map(\.udid))
    var next = screenshots.filter { bootedUDIDs.contains($0.key) }
    for (udid, image) in captured { next[udid] = image }
    screenshots = next
  }

  private static let screenshotDirectory: URL = {
    let dir = URL(fileURLWithPath: NSTemporaryDirectory(), isDirectory: true)
      .appendingPathComponent("simslim-screenshots", isDirectory: true)
    try? FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
    return dir
  }()

  func applyProfileToSelection() async {
    await applyProfile(to: selectedDevices)
  }

  func applyProfile(to devices: [SimulatorDevice]) async {
    await runBatch(action: "Applying", devices: devices, restoreToStock: false)
  }

  func applyProfile(to device: SimulatorDevice) async {
    await applyProfile(to: [device])
  }

  func restoreSelection() async {
    await runBatch(action: "Restoring", devices: selectedDevices, restoreToStock: true)
  }

  func restoreOriginalServices(for device: SimulatorDevice) async {
    await runBatch(action: "Restoring", devices: [device], restoreToStock: true)
  }

  func cloneSimulator(_ device: SimulatorDevice, named rawName: String) async {
    guard let backend, !isBusy(device) else { return }
    let name = rawName.trimmingCharacters(in: .whitespacesAndNewlines)
    setOperation("Cloning apps, data, and service profile…", for: device.udid)
    record(.info, "Cloning \(device.name) as \(name)")
    defer { clearOperation(for: device.udid) }

    do {
      let result = try await backend.clone(udid: device.udid, name: name)
      if let disabled = device.managedDisabled ?? lastKnownDisabled[device.udid] {
        setCachedDisabled(disabled, for: result.udid)
      }
      measurements.removeValue(forKey: result.udid)
      record(
        .success,
        "Cloned \(device.name) as \(result.name ?? name), including its service profile")
      selectedUDIDs = [result.udid]
      await refresh()
    } catch {
      await refresh()
      recordFailure("Could not clone \(device.name): \(error.localizedDescription)", present: true)
    }
  }

  func renameSimulator(_ device: SimulatorDevice, to rawName: String) async {
    guard let backend, !isBusy(device) else { return }
    let name = rawName.trimmingCharacters(in: .whitespacesAndNewlines)
    setOperation("Renaming simulator…", for: device.udid)
    record(.info, "Renaming \(device.name) to \(name)")
    defer { clearOperation(for: device.udid) }

    do {
      _ = try await backend.rename(udid: device.udid, name: name)
      record(.success, "Renamed \(device.name) to \(name)")
      await refresh()
      selectedUDIDs = [device.udid]
    } catch {
      recordFailure("Could not rename \(device.name): \(error.localizedDescription)", present: true)
    }
  }

  func eraseSimulators(_ devices: [SimulatorDevice]) async {
    await runManagementBatch(.erase, devices: devices)
  }

  func deleteSimulators(_ devices: [SimulatorDevice]) async {
    await runManagementBatch(.delete, devices: devices)
  }

  func bootSimulator(_ device: SimulatorDevice) async {
    guard let backend, !isBusy(device) else { return }
    setOperation("Booting simulator…", for: device.udid)
    record(.info, "Booting \(device.name)")
    defer { clearOperation(for: device.udid) }

    do {
      _ = try await backend.boot(udid: device.udid)
      record(.success, "Booted \(device.name)")
      await refresh()
    } catch {
      recordFailure("Could not boot \(device.name): \(error.localizedDescription)", present: true)
    }
  }

  func shutdownSimulator(_ device: SimulatorDevice) async {
    guard let backend, !isBusy(device) else { return }
    setOperation("Shutting down simulator…", for: device.udid)
    record(.info, "Shutting down \(device.name)")
    defer { clearOperation(for: device.udid) }

    do {
      _ = try await backend.shutdown(udid: device.udid)
      record(.success, "Shut down \(device.name)")
      await refresh()
    } catch {
      recordFailure(
        "Could not shut down \(device.name): \(error.localizedDescription)", present: true)
    }
  }

  func clearActivity() {
    activity.removeAll()
  }

  private func runBatch(action: String, devices snapshot: [SimulatorDevice], restoreToStock: Bool)
    async
  {
    guard batchProgress == nil, !isBusy(snapshot), !snapshot.isEmpty else { return }

    let failures = await runConcurrently(
      action: action, devices: snapshot, reservation: "Waiting to start…"
    ) { [weak self] device in
      guard let self else { return false }
      if restoreToStock {
        return await self.restore(device, presentErrors: false)
      }
      return await self.slim(device, presentErrors: false)
    }

    await refresh()
    finishBatch(
      action: restoreToStock ? "Restore" : "Profile update", total: snapshot.count,
      failures: failures)
  }

  private func diskCleanupBytes(
    for devices: [SimulatorDevice],
    categoryIDs: Set<String>
  ) -> Int64 {
    devices.reduce(0) { total, device in
      guard let plan = diskCleanupPlans[device.udid] else { return total }
      return total
        + categoryIDs.reduce(0) {
          $0 + plan.bytes(for: $1)
        }
    }
  }

  private func analyzeDisk(devices snapshot: [SimulatorDevice]) async {
    guard let backend, batchProgress == nil, !isBusy(snapshot), !snapshot.isEmpty else {
      return
    }

    let failures = await runConcurrently(
      action: "Analyzing", devices: snapshot, reservation: "Analyzing disk usage…"
    ) { [weak self] device in
      guard let self else { return false }
      do {
        self.diskCleanupPlans[device.udid] = try await backend.diskCleanupPlan(udid: device.udid)
        return true
      } catch {
        self.recordFailure(
          "Could not analyze \(device.name): \(error.localizedDescription)", present: false)
        return false
      }
    }

    if failures == 0 {
      record(.success, "Disk analysis finished for all \(snapshot.count) selected simulators")
    } else {
      finishBatch(action: "Disk analysis", total: snapshot.count, failures: failures)
    }
  }

  private func runManagementBatch(
    _ action: SimulatorManagementBatch, devices snapshot: [SimulatorDevice]
  ) async {
    guard let backend, batchProgress == nil, !isBusy(snapshot), !snapshot.isEmpty else {
      return
    }

    let failures = await runConcurrently(
      action: action.progressTitle, devices: snapshot, reservation: action.operationTitle
    ) { [weak self] device in
      guard let self else { return false }
      self.record(.info, "\(action.progressTitle) \(device.name)")
      do {
        switch action {
        case .erase:
          _ = try await backend.erase(udid: device.udid)
          self.measurements.removeValue(forKey: device.udid)
          self.setCachedDisabled(0, for: device.udid)
        case .delete:
          _ = try await backend.delete(udid: device.udid)
          self.measurements.removeValue(forKey: device.udid)
          self.diskSizes.removeValue(forKey: device.udid)
          self.diskSizeLoadingUDIDs.remove(device.udid)
          self.removeCachedDisabled(for: device.udid)
          self.selectedUDIDs.remove(device.udid)
        }
        self.record(.success, "\(action.pastTenseTitle) \(device.name)")
        return true
      } catch {
        self.recordFailure(
          "Could not \(action.verb) \(device.name): \(error.localizedDescription)",
          present: false)
        return false
      }
    }

    await refresh()
    finishBatch(action: action.completionTitle, total: snapshot.count, failures: failures)
  }

  private func slim(_ device: SimulatorDevice, presentErrors: Bool) async -> Bool {
    guard let backend else { return false }
    // runConcurrently owns this reservation and clears it; a defer here
    // could wipe a reservation another operation took in the meantime.
    setOperation("Applying service profile…", for: device.udid)
    record(.info, "Applying service profile to \(device.name)")
    do {
      let output = try await backend.slim(
        udid: device.udid,
        exceptCategories: keptCategoryIDs,
        keepLabels: keptServiceLabels,
        preserveBootState: preserveBootState
      )
      setCachedDisabled(disabledDaemonCount(for: device), for: device.udid)
      record(.success, "Updated \(device.name): \(summaryLine(output))")
      return true
    } catch {
      recordFailure(
        "Could not slim \(device.name): \(error.localizedDescription)", present: presentErrors)
      return false
    }
  }

  private func restore(_ device: SimulatorDevice, presentErrors: Bool) async -> Bool {
    guard let backend else { return false }
    // runConcurrently owns this reservation and clears it; a defer here
    // could wipe a reservation another operation took in the meantime.
    setOperation("Restoring stock services…", for: device.udid)
    record(.info, "Restoring \(device.name) to stock")
    do {
      let output = try await backend.restore(
        udid: device.udid, preserveBootState: preserveBootState)
      setCachedDisabled(0, for: device.udid)
      record(.success, "Restored \(device.name): \(summaryLine(output))")
      return true
    } catch {
      recordFailure(
        "Could not restore \(device.name): \(error.localizedDescription)", present: presentErrors)
      return false
    }
  }

  /// Runs `body` for every device with at most `heavyOperationLimit` in
  /// flight, keeping the batch banner in step and returning the failure count.
  /// Every device is reserved up front, so the controls for simulators outside
  /// the batch stay live while it works and nothing else can claim a device
  /// that is merely queued.
  private func runConcurrently(
    action: String,
    devices snapshot: [SimulatorDevice],
    reservation: String,
    body: @escaping @MainActor (SimulatorDevice) async -> Bool
  ) async -> Int {
    for device in snapshot {
      setOperation(reservation, for: device.udid)
    }
    var running: [String] = []
    var completed = 0
    var failures = 0
    func publish() {
      batchProgress = BatchProgress(
        completed: completed, total: snapshot.count, running: running, action: action)
    }
    publish()

    await withTaskGroup(of: (SimulatorDevice, Bool).self) { group in
      var next = 0
      func startNext() {
        guard next < snapshot.count else { return }
        let device = snapshot[next]
        next += 1
        running.append(device.name)
        group.addTask { @MainActor in (device, await body(device)) }
      }
      for _ in 0..<min(Self.heavyOperationLimit, snapshot.count) { startNext() }
      publish()

      while let (device, succeeded) = await group.next() {
        completed += 1
        if !succeeded { failures += 1 }
        clearOperation(for: device.udid)
        if let index = running.firstIndex(of: device.name) { running.remove(at: index) }
        startNext()
        publish()
      }
    }

    batchProgress = nil
    return failures
  }

  private func finishBatch(action: String, total: Int, failures: Int) {
    if failures == 0 {
      record(.success, "\(action) finished for all \(total) selected simulators")
    } else {
      let message =
        "\(action) finished with \(failures) failure\(failures == 1 ? "" : "s") out of \(total). Check Activity for details."
      recordFailure(message, present: true)
    }
  }

  private func updateStateCacheFromLiveDevices() {
    var changed = false
    for device in devices {
      guard let managedDisabled = device.managedDisabled else { continue }
      if lastKnownDisabled[device.udid] != managedDisabled {
        lastKnownDisabled[device.udid] = managedDisabled
        changed = true
      }
    }
    if changed { persistStateCache() }
  }

  private func updateMeasurementsFromDevices() {
    measurements = Dictionary(
      uniqueKeysWithValues: devices.compactMap { device in
        guard device.isBooted, let memory = device.memory else { return nil }
        return (device.udid, memory)
      })
  }

  private func scheduleDiskSizeRefresh(for snapshot: [SimulatorDevice]) {
    guard let backend else { return }
    guard diskSizeTask == nil else {
      diskReloadRequested = true
      return
    }

    let available = Set(snapshot.map(\.udid))
    diskSizes = diskSizes.filter { available.contains($0.key) }
    diskSizeLoadingUDIDs = available
    diskSizeTask = Task { [weak self] in
      guard let self else { return }
      await self.loadDiskSizes(for: snapshot, backend: backend)
      self.diskSizeTask = nil
      if self.diskReloadRequested {
        self.diskReloadRequested = false
        self.scheduleDiskSizeRefresh(for: self.devices)
      }
    }
  }

  private func loadDiskSizes(for snapshot: [SimulatorDevice], backend: SimSlimBackend) async {
    await withTaskGroup(of: (String, SimulatorDiskMeasurement?).self) { group in
      var nextIndex = 0
      let concurrentMeasurements = min(3, snapshot.count)

      for _ in 0..<concurrentMeasurements {
        let device = snapshot[nextIndex]
        nextIndex += 1
        group.addTask {
          let measurement = try? await backend.diskSize(udid: device.udid)
          return (device.udid, measurement)
        }
      }

      while let (udid, measurement) = await group.next() {
        if devices.contains(where: { $0.udid == udid }), let measurement {
          diskSizes[udid] = measurement
        }
        diskSizeLoadingUDIDs.remove(udid)

        if nextIndex < snapshot.count {
          let device = snapshot[nextIndex]
          nextIndex += 1
          group.addTask {
            let measurement = try? await backend.diskSize(udid: device.udid)
            return (device.udid, measurement)
          }
        }
      }
    }

    let available = Set(devices.map(\.udid))
    diskSizes = diskSizes.filter { available.contains($0.key) }
    diskSizeLoadingUDIDs.formIntersection(available)
  }

  private func setCachedDisabled(_ count: Int, for udid: String) {
    lastKnownDisabled[udid] = count
    persistStateCache()
  }

  private func removeCachedDisabled(for udid: String) {
    lastKnownDisabled.removeValue(forKey: udid)
    persistStateCache()
  }

  private func persistStateCache() {
    UserDefaults.standard.set(lastKnownDisabled, forKey: Self.stateCacheKey)
  }

  private func setOperation(_ message: String, for udid: String) {
    activeOperations[udid] = message
  }

  private func clearOperation(for udid: String) {
    activeOperations.removeValue(forKey: udid)
  }

  private func record(_ level: ActivityEntry.Level, _ message: String) {
    activity.insert(ActivityEntry(level: level, message: message), at: 0)
    if activity.count > 100 {
      activity.removeLast(activity.count - 100)
    }
  }

  private func recordFailure(_ message: String, present: Bool) {
    record(.failure, message)
    if present {
      presentedError = PresentedError(message: message)
    }
  }

  private func summaryLine(_ output: String) -> String {
    output
      .split(separator: "\n")
      .last
      .map(String.init) ?? "Done"
  }
}

private enum SimulatorManagementBatch {
  case erase
  case delete

  var verb: String {
    switch self {
    case .erase: return "erase"
    case .delete: return "delete"
    }
  }

  var progressTitle: String {
    switch self {
    case .erase: return "Erasing"
    case .delete: return "Deleting"
    }
  }

  var operationTitle: String {
    switch self {
    case .erase: return "Erasing simulator…"
    case .delete: return "Deleting simulator…"
    }
  }

  var pastTenseTitle: String {
    switch self {
    case .erase: return "Erased"
    case .delete: return "Deleted"
    }
  }

  var completionTitle: String {
    switch self {
    case .erase: return "Erase"
    case .delete: return "Deletion"
    }
  }
}
