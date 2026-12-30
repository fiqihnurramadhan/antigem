package ai.antigem.data.agent.claude

import ai.antigem.data.remote.AgyBridgeService
import java.util.Collections
import java.util.concurrent.atomic.AtomicInteger
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.serialization.json.JsonPrimitive
import okhttp3.MediaType.Companion.toMediaType
import okhttp3.OkHttpClient
import okhttp3.Protocol
import okhttp3.Response
import okhttp3.ResponseBody.Companion.toResponseBody
import okio.Buffer
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

/** The app's side of several Claude accounts, against a bridge in memory (the real one: pkg/claude/accounts_test.go). */
class ClaudeAccountsTest {
    private val names = Collections.synchronizedList(mutableListOf("default", "work"))
    @Volatile private var active = "default"
    @Volatile private var accountsAnswer: Pair<Int, String>? = null
    @Volatile private var settingsFail = false
    /** Account → settings.json, as the bridge has them. */
    private val settings = Collections.synchronizedMap(mutableMapOf("default" to """{"model":"home"}""", "work" to """{"model":"office"}"""))

    private fun list() = """{"success":true,"accounts":[${names.joinToString(",") {
        """{"name":"$it","active":${it == active},"signed_in":true,"email":"$it@example.com","path":"${if (it == "default") "~/.claude" else "~/.claude-accounts/$it"}"}"""
    }}]}"""

    private fun answer(method: String, path: String, body: String): Pair<Int, String> = when {
        path == "/status" -> 200 to """{"success":true,"installed":true,"version":"1","auth":{"loggedIn":true,"email":"$active@example.com"}}"""
        path == "/usage" -> 200 to """{"success":true,"usage":{"subscription_type":"$active"}}"""
        path == "/settings" && method == "GET" -> if (settingsFail) 500 to """{"success":false,"error":"broken"}""" else
            200 to """{"success":true,"path":"p","settings":${settings[active]}}"""
        path == "/settings" -> { settings[active] = body.removePrefix("""{"settings":""").removeSuffix("}"); 200 to """{"success":true}""" }
        path == "/accounts" -> accountsAnswer ?: (200 to list())
        path == "/accounts/use" -> { active = body.substringAfter(":\"").substringBefore('"'); 200 to list() }
        path == "/accounts/remove" -> body.substringAfter(":\"").substringBefore('"').let { name ->
            if (name == active) 200 to """{"success":false,"error":"it is active"}""" else { names.remove(name); 200 to list() }
        }
        else -> 404 to """{"success":false,"error":"unknown claude endpoint"}"""
    }

    private val http = OkHttpClient.Builder().addInterceptor { chain ->
        val request = chain.request()
        val body = request.body?.let { b -> Buffer().also { b.writeTo(it) }.readUtf8() }.orEmpty()
        val (code, text) = answer(request.method, request.url.encodedPath.substringAfter("/api/claude"), body)
        Response.Builder().request(request).protocol(Protocol.HTTP_1_1).code(code).message("")
            .body(text.toResponseBody("application/json".toMediaType())).build()
    }.build()

    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.Default.limitedParallelism(1)) // like the main thread
    private val client = ClaudeBridgeClient(AgyBridgeService(http))
    private val manager = ClaudeAccountManager(scope, client)

    @After
    fun stop() = scope.cancel()

    private fun waitFor(what: String, ok: () -> Boolean) {
        val end = System.currentTimeMillis() + 5_000
        while (!ok()) {
            if (System.currentTimeMillis() > end) throw AssertionError("timed out: $what")
            Thread.sleep(5)
        }
    }

    private fun shown(account: String) = manager.activeAccount?.name == account &&
        manager.status.value?.auth?.email == "$account@example.com" && manager.usage.value?.subscription_type == account

    @Test
    fun switchingReplacesEverythingOfTheAccountBefore() {
        val switched = AtomicInteger()
        manager.onAccountSwitched = {
            assertNull("the old account's usage is still shown", manager.usage.value)
            switched.incrementAndGet()
        }
        manager.refreshStatus()
        waitFor("the first account") { shown("default") }
        assertEquals("~/.claude", ClaudeAccountManager.activeDir)
        assertEquals(0, switched.get())

        manager.useAccount("work")
        waitFor("the other account") { shown("work") }
        assertEquals("~/.claude-accounts/work", ClaudeAccountManager.activeDir)
        assertFalse(manager.isBusy.value)
        // a later check of the same account is no switch
        manager.refreshStatus()
        waitFor("the check ends") { !manager.isCheckingStatus.value }
        assertEquals(1, switched.get())

        // changed from another window or device
        active = "default"
        manager.refreshStatus()
        waitFor("the change is noticed") { shown("default") && switched.get() == 2 }
    }

    @Test
    fun aRefusedChangeLeavesTheListAlone() {
        val removed = Collections.synchronizedList(mutableListOf<String>())
        manager.onAccountRemoved = { removed += it }
        active = "work"
        manager.refreshStatus()
        waitFor("the list") { manager.accounts.value.size == 2 }
        manager.removeAccount("work")
        waitFor("the answer") { !manager.isBusy.value }
        assertEquals(listOf("default", "work"), manager.accounts.value.map { it.name })
        assertTrue("the chats of an account that is still there were forgotten", removed.isEmpty())
    }

    @Test
    fun aDeletedAccountIsReportedOnceItIsGone() {
        val removed = Collections.synchronizedList(mutableListOf<Pair<String, List<String>>>())
        manager.onAccountRemoved = { name -> removed += name to manager.accounts.value.map { it.name } }
        manager.refreshStatus()
        waitFor("the list") { manager.accounts.value.size == 2 }
        manager.removeAccount("work")
        waitFor("the account is gone") { removed.isNotEmpty() }
        assertEquals(listOf("work" to listOf("default")), removed.toList())

        // another machine without that account: nothing was deleted
        names += "work"
        manager.refreshStatus()
        waitFor("the list") { manager.accounts.value.size == 2 }
        names -= "work"
        manager.refreshStatus()
        waitFor("the other machine's list") { manager.accounts.value.size == 1 }
        assertEquals(1, removed.size)
    }

    @Test
    fun theSameSignInTwiceIsFound() {
        val home = ClaudeAccount("default", signed_in = true, email = "me@example.com", organization = "Me")
        val again = ClaudeAccount("work", signed_in = true, email = "Me@example.com", organization = "Me")
        assertEquals(home, listOf(home, again).sameSignInAs(again))
        // one person in two organizations has two accounts
        val company = again.copy(organization = "Company")
        assertNull(listOf(home, company).sameSignInAs(company))
        val signedOut = again.copy(signed_in = false)
        assertNull(listOf(home, signedOut).sameSignInAs(signedOut))
        assertNull(listOf(home, signedOut).sameSignInAs(home))
        val unknown = ClaudeAccount("a", signed_in = true)
        assertNull(listOf(unknown, ClaudeAccount("b", signed_in = true)).sameSignInAs(unknown))
    }

    @Test
    fun aBridgeWithoutAccountsOffersNone() {
        for (old in listOf(404 to """{"success":false,"error":"unknown claude endpoint"}""", 404 to "404 page not found")) {
            accountsAnswer = null
            manager.refreshStatus()
            waitFor("the list") { manager.accounts.value.size == 2 }
            accountsAnswer = old
            manager.refreshStatus()
            waitFor("the list is gone") { manager.accounts.value.isEmpty() }
            assertEquals("~/.claude", ClaudeAccountManager.activeDir)
        }
    }

    @Test
    fun aSettingIsNeverSavedOverTheOtherAccountsFile() {
        val config = ClaudeConfigManager(scope, client)
        config.loadSettings()
        waitFor("the settings") { config.settings.value != null }
        active = "work"
        config.onAccountSwitched()
        config.setValue("language", JsonPrimitive("id"))
        waitFor("saved") { settings["work"]!!.contains("language") }
        assertEquals("""{"model":"office","language":"id"}""", settings["work"])
        assertEquals("""{"model":"home"}""", settings["default"])
    }

    @Test
    fun aSettingIsNotSavedWhenTheFileCouldNotBeRead() {
        settingsFail = true
        val config = ClaudeConfigManager(scope, client)
        config.setValue("language", JsonPrimitive("id"))
        waitFor("the error") { config.settingsError.value != null }
        Thread.sleep(100)
        assertEquals("""{"model":"home"}""", settings["default"])
    }

    @Test
    fun accountNames() {
        for (good in listOf("work", "a", "Work-2_x", "a".repeat(32))) assertTrue(good, ClaudeAccount.isValidName(good))
        for (bad in listOf("", "default", "DEFAULT", "-a", "a b", "a/b", "..", "é", "a".repeat(33))) assertFalse(bad, ClaudeAccount.isValidName(bad))
    }
}
