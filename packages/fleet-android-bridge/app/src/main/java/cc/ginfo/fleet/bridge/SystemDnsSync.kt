package cc.ginfo.fleet.bridge

import android.content.Context
import android.net.ConnectivityManager
import android.net.LinkProperties
import android.net.Network
import android.util.Log
import java.io.File
import java.net.InetAddress

/**
 * Mirrors the device's active network DNS servers into FLEET_HOME/resolv.conf
 * so the embedded Go agent uses the phone's own resolver instead of falling
 * back to hardcoded public DNS servers. Android 11+ removed `getprop net.dns*`,
 * leaving ConnectivityManager LinkProperties as the authoritative source.
 */
object SystemDnsSync {
    private const val TAG = "FleetDnsSync"
    private const val FILE_NAME = "resolv.conf"

    private val lock = Object()
    private var callback: ConnectivityManager.NetworkCallback? = null

    fun resolvFile(ctx: Context): File = File(AgentProcess.home(ctx), FILE_NAME)

    /** Reads the current default network's DNS servers and updates resolv.conf. */
    fun refresh(ctx: Context): File {
        val app = ctx.applicationContext
        val file = resolvFile(app)
        try {
            val cm = app.getSystemService(Context.CONNECTIVITY_SERVICE) as? ConnectivityManager
            val lp = cm?.activeNetwork?.let { cm.getLinkProperties(it) }
            write(file, lp?.dnsServers.orEmpty())
        } catch (t: Throwable) {
            Log.w(TAG, "failed to read system DNS servers", t)
        }
        return file
    }

    /** Begins tracking default network changes to keep resolv.conf current. */
    fun start(ctx: Context) {
        val app = ctx.applicationContext
        refresh(app)
        synchronized(lock) {
            if (callback != null) return
            val cm = app.getSystemService(Context.CONNECTIVITY_SERVICE) as? ConnectivityManager ?: return
            val file = resolvFile(app)
            val cb = object : ConnectivityManager.NetworkCallback() {
                override fun onAvailable(network: Network) {
                    try {
                        write(file, cm.getLinkProperties(network)?.dnsServers.orEmpty())
                    } catch (_: Throwable) {
                    }
                }

                override fun onLinkPropertiesChanged(network: Network, linkProperties: LinkProperties) {
                    try {
                        write(file, linkProperties.dnsServers)
                    } catch (_: Throwable) {
                    }
                }

                override fun onLost(network: Network) {
                    refresh(app)
                }
            }
            try {
                cm.registerDefaultNetworkCallback(cb)
                callback = cb
            } catch (t: Throwable) {
                Log.w(TAG, "failed to register network callback", t)
            }
        }
    }

    /** Stops tracking default network changes. */
    fun stop(ctx: Context) {
        synchronized(lock) {
            val cb = callback ?: return
            callback = null
            try {
                val cm = ctx.applicationContext.getSystemService(Context.CONNECTIVITY_SERVICE) as? ConnectivityManager
                cm?.unregisterNetworkCallback(cb)
            } catch (_: Throwable) {
            }
        }
    }

    internal fun formatResolvConf(servers: List<InetAddress>): String {
        val seen = LinkedHashSet<String>()
        for (addr in servers) {
            if (addr.isAnyLocalAddress || addr.isMulticastAddress) continue
            val host = addr.hostAddress?.trim()?.takeIf { it.isNotEmpty() } ?: continue
            seen.add(host)
        }
        if (seen.isEmpty()) return ""
        return seen.joinToString(separator = "\n", postfix = "\n") { "nameserver $it" }
    }

    private fun write(file: File, servers: List<InetAddress>) {
        val content = formatResolvConf(servers)
        synchronized(lock) {
            if (file.isFile && runCatching { file.readText(Charsets.UTF_8) }.getOrNull() == content) {
                return
            }
            val tmp = File(file.parentFile, "${file.name}.tmp")
            tmp.writeText(content, Charsets.UTF_8)
            tmp.setReadable(false, false)
            tmp.setReadable(true, true)
            tmp.setWritable(false, false)
            tmp.setWritable(true, true)
            if (!tmp.renameTo(file)) {
                file.writeText(content, Charsets.UTF_8)
                tmp.delete()
            }
        }
    }
}
