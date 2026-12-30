package ai.antigem.data.agent.claude

import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Job
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableSharedFlow
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.SharedFlow
import kotlinx.coroutines.flow.SharingStarted
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asSharedFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.combine
import kotlinx.coroutines.flow.stateIn
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import ai.antigem.i18n.L

/**
 * Claude Code account: CLI/auth status, plan usage, OAuth sign-in and sign-out (all through the bridge). With several
 * accounts, all of these are about the active one.
 */
class ClaudeAccountManager(
    private val scope: CoroutineScope,
    private val client: ClaudeBridgeClient
) {
    private val _status = MutableStateFlow<ClaudeCliStatus?>(null)
    /** `claude --version` + `claude auth status --json`; null until the first check. */
    val status: StateFlow<ClaudeCliStatus?> = _status.asStateFlow()

    private val _statusError = MutableStateFlow<String?>(null)
    /** Why the last check failed (bridge unreachable, outdated, `auth status` error); null when it worked. */
    val statusError: StateFlow<String?> = _statusError.asStateFlow()

    /** Set when the last check failed: BRIDGE_OFFLINE, BRIDGE_OUTDATED or ERROR. */
    private val _failure = MutableStateFlow<ClaudeStatus?>(null)
    private val _checking = MutableStateFlow(false)
    /** Includes rechecks that keep the last CLI result on screen. */
    val isCheckingStatus: StateFlow<Boolean> = _checking.asStateFlow()

    private val _usage = MutableStateFlow<ClaudeUsageInfo?>(null)
    val usage: StateFlow<ClaudeUsageInfo?> = _usage.asStateFlow()

    private val _login = MutableStateFlow<ClaudeLoginState?>(null)
    /** In-progress sign-in (null when none). */
    val login: StateFlow<ClaudeLoginState?> = _login.asStateFlow()

    private val _isBusy = MutableStateFlow(false)
    val isBusy: StateFlow<Boolean> = _isBusy.asStateFlow()

    private val _messages = MutableSharedFlow<String>(extraBufferCapacity = 4)
    /** One-off feedback for toasts. */
    val messages: SharedFlow<String> = _messages.asSharedFlow()

    /** Called after sign-in / sign-out so model info and chats refresh. */
    var onAccountChanged: () -> Unit = {}

    private val _accounts = MutableStateFlow<List<ClaudeAccount>>(emptyList())
    /** Every account, the first one ahead; empty until known and on a bridge without accounts (an older one, a PC). */
    val accounts: StateFlow<List<ClaudeAccount>> = _accounts.asStateFlow()

    val activeAccount: ClaudeAccount? get() = _accounts.value.find { it.active }

    /** Called when another account became the active one: everything loaded from the account before is outdated. */
    var onAccountSwitched: () -> Unit = {}

    /** Called when an account was deleted here, with its chats. */
    var onAccountRemoved: (name: String) -> Unit = {}

    /** One status for the UI: the last check plus any sign-in in progress. */
    val state: StateFlow<ClaudeStatus> = combine(_status, _failure, _login, _checking) { st, failure, login, checking ->
        when {
            login != null -> ClaudeStatus.SIGNING_IN
            // re-checking after a failure (or before the first answer) shows progress; a periodic re-check does not
            checking && (failure != null || st == null) -> ClaudeStatus.CHECKING
            failure != null -> failure
            st == null -> ClaudeStatus.CHECKING
            !st.installed -> ClaudeStatus.NOT_INSTALLED
            st.auth == null && st.auth_error != null -> ClaudeStatus.ERROR
            st.auth?.loggedIn == true -> ClaudeStatus.READY
            else -> ClaudeStatus.SIGNED_OUT
        }
    }.stateIn(scope, SharingStarted.Eagerly, ClaudeStatus.CHECKING)

    private var pollJob: Job? = null
    private var statusJob: Job? = null

    val isLoggedIn: Boolean get() = _status.value?.auth?.loggedIn == true

    fun refreshStatus() {
        statusJob?.cancel()
        _checking.value = true
        statusJob = scope.launch {
            var result = client.status()
            // right after launch the local server is still coming up: keep "Checking…" and look again
            while (result.exceptionOrNull()?.isBridgeUnreachable() == true && BridgeStartup.isStartingUp()) {
                delay(2_000)
                if (!isActive) return@launch
                result = client.status()
            }
            if (!isActive) return@launch
            if (result.isSuccess || result.exceptionOrNull() is ClaudeBridgeOutdatedException) BridgeStartup.markReached()
            result
                .onSuccess {
                    _status.value = it
                    _failure.value = null
                    _statusError.value = it.auth_error?.let { e -> L.agent.claudeAccountManager.couldNotReadTheSignIn(e) }
                    if (it.installed && it.auth?.loggedIn == true) refreshUsage(false) else clearUsage()
                    refreshAccounts()
                }
                .onFailure {
                    val failure = classify(it)
                    _failure.value = failure
                    _statusError.value = when (failure) {
                        ClaudeStatus.BRIDGE_OUTDATED -> it.message
                        ClaudeStatus.BRIDGE_OFFLINE -> it.message?.let { m -> L.agent.claudeAccountManager.couldNotReachTheBridgeError(m) } ?: L.agent.claudeAccountManager.couldNotReachTheBridge
                        else -> it.message ?: L.agent.claudeAccountManager.statusCheckFailed
                    }
                }
            // (not when the accounts showed a switch, which started a new check)
            if (isActive) _checking.value = false
        }
    }

    private fun clearUsage() {
        _usage.value = null
        _usageError.value = null
        _usageUpdatedAt.value = 0L
    }

    /** The list also changes with each sign-in and sign-out (e-mail), so it is read along with the status. */
    private suspend fun refreshAccounts() {
        client.accounts()
            .onSuccess { acceptAccounts(if (it.success) it.accounts else emptyList()) }
            .onFailure { if (it is ClaudeBridgeOutdatedException) acceptAccounts(emptyList()) }
    }

    private fun acceptAccounts(list: List<ClaudeAccount>) {
        val known = _accounts.value.isNotEmpty() && list.isNotEmpty()
        val before = activeAccount?.name
        _accounts.value = list
        val now = activeAccount
        activeDir = now?.path?.ifBlank { null } ?: DEFAULT_DIR
        if (!known || now?.name == before) return
        // nothing of the other account may stay on screen under this one's name
        usageJob?.cancel()
        clearUsage()
        _status.value = null
        refreshStatus()
        onAccountSwitched()
    }

    fun addAccount(name: String, done: (added: Boolean) -> Unit) = changeAccounts("add", name, done)

    fun useAccount(name: String, done: (active: Boolean) -> Unit = {}) = changeAccounts("use", name, done)

    fun removeAccount(name: String) = changeAccounts("remove", name)

    private fun changeAccounts(action: String, name: String, done: (Boolean) -> Unit = {}) {
        if (_isBusy.value) return
        _isBusy.value = true
        scope.launch {
            val result = client.accountAction(action, name)
            _isBusy.value = false
            val list = result.getOrNull()?.takeIf { it.success }?.accounts
            if (list != null) {
                acceptAccounts(list)
                if (action == "remove") onAccountRemoved(name)
                else activeAccount?.let { _messages.tryEmit(L.agent.claudeAccountManager.newChatsUse(it.label)) }
            } else {
                val error = result.getOrNull()?.error ?: result.exceptionOrNull()?.message ?: L.agent.claudeAccountManager.cannotReachTheBridge
                _messages.tryEmit(L.agent.claudeAccountManager.couldNotChangeAccount(error))
            }
            done(list != null)
        }
    }

    /** The AGY connection saw the bridge go away; Claude goes through the same bridge. */
    fun onBridgeOffline() {
        statusJob?.cancel()
        _checking.value = false
        _failure.value = ClaudeStatus.BRIDGE_OFFLINE
        _statusError.value = L.agent.claudeAccountManager.theBridgeIsNotRunning
    }

    private fun classify(error: Throwable): ClaudeStatus = when {
        error is ClaudeBridgeOutdatedException -> ClaudeStatus.BRIDGE_OUTDATED
        error.isBridgeUnreachable() -> ClaudeStatus.BRIDGE_OFFLINE
        else -> ClaudeStatus.ERROR
    }

    private val _isRefreshingUsage = MutableStateFlow(false)
    val isRefreshingUsage: StateFlow<Boolean> = _isRefreshingUsage.asStateFlow()

    private val _usageError = MutableStateFlow<String?>(null)
    /** Why the last plan-usage refresh failed (null after a success). */
    val usageError: StateFlow<String?> = _usageError.asStateFlow()

    private val _usageUpdatedAt = MutableStateFlow(0L)
    /** When plan usage was last loaded (ms). */
    val usageUpdatedAt: StateFlow<Long> = _usageUpdatedAt.asStateFlow()

    /** Called after a forced (not cached) usage fetch succeeded: its numbers are the newest there are. */
    var onFreshUsage: (() -> Unit)? = null

    private var usageJob: Job? = null
    private var usageJobForced = false
    private var usageGen = 0

    /**
     * [recheckSignIn]: check the sign-in again once the usage is in. `claude auth status` keeps saying "logged in" with an
     * expired login; asking for usage makes the CLI try to renew it, and when that fails it forgets the login, so the
     * check after it sees the sign-out (the app then shows the sign-in instead of failing the next message).
     */
    fun refreshUsage(force: Boolean = true, recheckSignIn: Boolean = false) {
        if (usageJob?.isActive == true) {
            // a manual refresh must not be swallowed by a cached check already on its way (e.g. the sheet opening)
            if (!force || usageJobForced) return
            usageJob?.cancel()
        }
        _isRefreshingUsage.value = true
        usageJobForced = force
        val gen = ++usageGen
        usageJob = scope.launch {
            try {
                client.usage(force)
                    .onSuccess { resp ->
                        if (resp.success) {
                            _usage.value = resp.usage
                            _usageError.value = null
                            _usageUpdatedAt.value = System.currentTimeMillis()
                            if (force) onFreshUsage?.invoke()
                        } else _usageError.value = resp.error ?: L.agent.claudeAccountManager.claudeCodeDidNotReturnUsage
                    }
                    .onFailure { if (it !is kotlinx.coroutines.CancellationException) _usageError.value = it.message ?: L.agent.claudeAccountManager.cannotReachTheBridge }
            } finally {
                // a newer refresh that replaced this one owns the spinner
                if (gen == usageGen) {
                    _isRefreshingUsage.value = false
                    if (recheckSignIn) refreshStatus()
                }
            }
        }
    }

    /** method: "claudeai" (Pro/Max subscription) or "console" (API billing). */
    fun startLogin(method: String) {
        if (_isBusy.value) return
        _isBusy.value = true
        scope.launch {
            client.startLogin(method)
                .onSuccess { resp ->
                    val st = resp.login
                    if (resp.success && st != null) {
                        _login.value = st
                        pollLogin(st.login_id)
                    } else {
                        _messages.tryEmit("Sign-in could not start: ${resp.error ?: "unknown error"}")
                        _isBusy.value = false
                    }
                }
                .onFailure {
                    _messages.tryEmit("Sign-in could not start: ${it.message}")
                    _isBusy.value = false
                }
        }
    }

    /** The code shown on platform.claude.com after a manual sign-in (`code#state`). */
    fun submitCode(code: String) {
        val id = _login.value?.login_id ?: return
        scope.launch {
            client.submitLoginCode(id, code)
                .onSuccess { if (!it.success) _messages.tryEmit("Code rejected: ${it.error}") }
                .onFailure { _messages.tryEmit("Could not send code: ${it.message}") }
        }
    }

    fun cancelLogin() {
        val id = _login.value?.login_id
        pollJob?.cancel()
        _login.value = null
        _isBusy.value = false
        if (id != null) scope.launch { client.cancelLogin(id) }
    }

    fun logout() {
        scope.launch {
            _isBusy.value = true
            client.logout()
                .onSuccess {
                    if (it.success) _messages.tryEmit("Signed out of Claude") else _messages.tryEmit("Sign-out failed: ${it.error}")
                }
                .onFailure { _messages.tryEmit("Sign-out failed: ${it.message}") }
            _isBusy.value = false
            _usage.value = null
            refreshStatus()
            onAccountChanged()
        }
    }

    private fun pollLogin(id: String) {
        pollJob?.cancel()
        pollJob = scope.launch {
            while (isActive) {
                delay(1500)
                val st = client.loginState(id).getOrNull()?.login ?: continue
                _login.value = st
                when (st.state) {
                    "success" -> {
                        _messages.tryEmit("Signed in to Claude")
                        finishLogin()
                        return@launch
                    }
                    "error", "cancelled" -> {
                        _messages.tryEmit("Sign-in failed: ${st.error ?: st.state}")
                        _login.value = null
                        _isBusy.value = false
                        return@launch
                    }
                }
            }
        }
    }

    private fun finishLogin() {
        _login.value = null
        _isBusy.value = false
        refreshStatus()
        onAccountChanged()
    }

    companion object {
        private const val DEFAULT_DIR = "~/.claude"

        /** Config folder of the active account, for code that writes a file into it without this manager. */
        @Volatile var activeDir: String = DEFAULT_DIR
            private set
    }
}
