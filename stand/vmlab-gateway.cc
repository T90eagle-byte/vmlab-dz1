#include "ns3/core-module.h"
#include "ns3/fd-net-device-module.h"
#include "ns3/internet-module.h"
#include "ns3/network-module.h"
#include "ns3/point-to-point-module.h"

#include <csignal>
#include <iostream>
#include <net/if.h>
#include <sched.h>
#include <string>

#if __has_include("vmlab-build-source.h")
#include "vmlab-build-source.h"
#else
#define VMLAB_SOURCE_SHA256 "unknown"
#endif

namespace
{
using namespace ns3;

volatile std::sig_atomic_t stopRequested = 0;

void
HandleStop(int)
{
    stopRequested = 1;
}

void
StopModel(Ptr<FdNetDevice> left, Ptr<FdNetDevice> right)
{
    // Close the raw sockets and join their reader threads before destroying the simulator.
    left->Stop(Seconds(0));
    right->Stop(Seconds(0));
    Simulator::Stop(MilliSeconds(1));
}

void
CheckStop(Ptr<FdNetDevice> left, Ptr<FdNetDevice> right)
{
    if (stopRequested)
    {
        StopModel(left, right);
        return;
    }
    Simulator::Schedule(MilliSeconds(100), &CheckStop, left, right);
}

Ptr<FdNetDevice>
AttachEthernet(Ptr<Node> router, const std::string& name, const char* mac, uint32_t queuePackets)
{
    EmuFdNetDeviceHelper ethernet;
    ethernet.SetDeviceName(name);
    auto device = DynamicCast<FdNetDevice>(ethernet.Install(router).Get(0));
    device->SetAddress(Mac48Address(mac));
    device->SetAttribute("RxQueueSize", UintegerValue(queuePackets));
    return device;
}

void
ConfigureRoute(Ptr<Node> node,
               Ptr<NetDevice> ethernet,
               Ptr<NetDevice> transit,
               const char* destination,
               Ipv4Address nextHop)
{
    auto ipv4 = node->GetObject<Ipv4>();
    auto ethernetIndex = ipv4->GetInterfaceForDevice(ethernet);
    auto transitIndex = ipv4->GetInterfaceForDevice(transit);
    ipv4->SetForwarding(ethernetIndex, true);
    ipv4->SetForwarding(transitIndex, true);

    Ipv4StaticRoutingHelper routing;
    routing.GetStaticRouting(ipv4)->AddNetworkRouteTo(Ipv4Address(destination),
                                                      Ipv4Mask("/24"),
                                                      nextHop,
                                                      transitIndex);
}
} // namespace

int
main(int argc, char* argv[])
{
    using namespace ns3;
    std::string left;
    std::string right;
    std::string attemptId;
    bool buildInfo = false;
    uint32_t delayMs = 0;
    uint32_t durationSeconds = 120;
    uint32_t hardLimitMs = 100;
    uint64_t run = 1;
    CommandLine command(__FILE__);
    command.AddValue("left", "Network interface connected to Client", left);
    command.AddValue("right", "Network interface connected to Server", right);
    command.AddValue("delay-ms", "One-way transit delay in milliseconds (0 or 25)", delayMs);
    command.AddValue("duration-s", "Maximum simulation duration in seconds", durationSeconds);
    command.AddValue("hard-limit-ms", "Maximum lag behind wall clock in milliseconds", hardLimitMs);
    command.AddValue("run", "ns-3 run number matching the series repeat", run);
    command.AddValue("attempt-id", "Orchestrator attempt ID", attemptId);
    command.AddValue("build-info", "Print compiler and source fingerprint and exit", buildInfo);
    command.Parse(argc, argv);

    if (buildInfo)
    {
        std::cout << "compiler=" << __VERSION__ << "\n"
                  << "source_sha256=" << VMLAB_SOURCE_SHA256 << "\n";
        return 0;
    }

    if (left == right || left == "lo" || right == "lo" || if_nametoindex(left.c_str()) == 0 ||
        if_nametoindex(right.c_str()) == 0 || (delayMs != 0 && delayMs != 25) ||
        durationSeconds == 0 || hardLimitMs == 0 || run == 0)
    {
        std::cerr << "Provide two distinct Ethernet interfaces and valid timing parameters.\n";
        return 2;
    }

    GlobalValue::Bind("SimulatorImplementationType", StringValue("ns3::RealtimeSimulatorImpl"));
    GlobalValue::Bind("ChecksumEnabled", BooleanValue(true));
    Config::SetDefault("ns3::RealtimeSimulatorImpl::SynchronizationMode", StringValue("HardLimit"));
    Config::SetDefault("ns3::RealtimeSimulatorImpl::HardLimit", TimeValue(MilliSeconds(hardLimitMs)));
    RngSeedManager::SetSeed(100);
    RngSeedManager::SetRun(run);

    NodeContainer routers;
    routers.Create(2);
    InternetStackHelper stack;
    stack.SetIpv6StackInstall(false);
    stack.Install(routers);

    constexpr uint32_t ethernetQueuePackets = 1000;
    // Fixed gateway MACs keep Client and Server ARP caches valid across model restarts.
    auto leftDevice = AttachEthernet(routers.Get(0), left, "02:00:00:03:00:01", ethernetQueuePackets);
    auto rightDevice = AttachEthernet(routers.Get(1), right, "02:00:00:03:00:02", ethernetQueuePackets);
    PointToPointHelper link;
    link.SetDeviceAttribute("DataRate", StringValue("10Mbps"));
    link.SetChannelAttribute("Delay", TimeValue(MilliSeconds(delayMs)));
    link.SetQueue("ns3::DropTailQueue", "MaxSize", QueueSizeValue(QueueSize("100p")));
    auto transit = link.Install(routers);
    Ptr<RateErrorModel> loss[2];
    for (uint32_t index = 0; index < transit.GetN(); ++index)
    {
        auto errors = CreateObject<RateErrorModel>();
        errors->SetUnit(RateErrorModel::ERROR_UNIT_PACKET);
        errors->SetRate(0);
        errors->AssignStreams(index);
        DynamicCast<PointToPointNetDevice>(transit.Get(index))->SetReceiveErrorModel(errors);
        loss[index] = errors;
    }

    Ipv4AddressHelper address;
    address.SetBase("10.10.10.0", "/24");
    address.Assign(NetDeviceContainer(leftDevice));
    address.SetBase("10.20.20.0", "/24");
    address.Assign(NetDeviceContainer(rightDevice));
    address.SetBase("172.20.0.0", "/30");
    auto transitAddresses = address.Assign(transit);
    ConfigureRoute(routers.Get(0), leftDevice, transit.Get(0), "10.20.20.0", transitAddresses.GetAddress(1));
    ConfigureRoute(routers.Get(1), rightDevice, transit.Get(1), "10.10.10.0", transitAddresses.GetAddress(0));

    auto channel = DynamicCast<PointToPointChannel>(transit.Get(0)->GetChannel());
    TimeValue actualDelay;
    DataRateValue actualRate, reverseRate;
    UintegerValue leftRxQueue, rightRxQueue;
    channel->GetAttribute("Delay", actualDelay);
    transit.Get(0)->GetAttribute("DataRate", actualRate);
    transit.Get(1)->GetAttribute("DataRate", reverseRate);
    leftDevice->GetAttribute("RxQueueSize", leftRxQueue);
    rightDevice->GetAttribute("RxQueueSize", rightRxQueue);
    auto leftQueue = DynamicCast<PointToPointNetDevice>(transit.Get(0))->GetQueue()->GetMaxSize();
    auto rightQueue = DynamicCast<PointToPointNetDevice>(transit.Get(1))->GetQueue()->GetMaxSize();
    auto simulator = DynamicCast<RealtimeSimulatorImpl>(Simulator::GetImplementation());
    if (!simulator)
    {
        std::cerr << "The running model requires RealtimeSimulatorImpl.\n";
        return 2;
    }
    std::signal(SIGINT, HandleStop);
    std::signal(SIGTERM, HandleStop);
    Simulator::Schedule(MilliSeconds(100), [=]() {
        struct sched_param parameters{};
        int policy = sched_getscheduler(0);
        int priority = sched_getparam(0, &parameters) == 0 ? parameters.sched_priority : -1;
        std::cout << "ready";
        if (!attemptId.empty())
        {
            std::cout << " attempt_id=" << attemptId;
        }
        std::cout << " left=" << left << " right=" << right
                  << " rate_bps=" << actualRate.Get().GetBitRate()
                  << " reverse_rate_bps=" << reverseRate.Get().GetBitRate()
                  << " delay_ms=" << actualDelay.Get().GetMilliSeconds()
                  << " loss_percent=" << loss[1]->GetRate() * 100
                  << " reverse_loss_percent=" << loss[0]->GetRate() * 100
                  << " queue_packets=" << leftQueue.GetValue()
                  << " reverse_queue_packets=" << rightQueue.GetValue()
                  << " fd_queue_packets=" << leftRxQueue.Get()
                  << " right_fd_queue_packets=" << rightRxQueue.Get()
                  << " simulator=" << simulator->GetInstanceTypeId().GetName()
                  << " synchronization="
                  << (simulator->GetSynchronizationMode() == RealtimeSimulatorImpl::SYNC_HARD_LIMIT
                          ? "HardLimit"
                          : "BestEffort")
                  << " hard_limit_ms=" << simulator->GetHardLimit().GetMilliSeconds()
                  << " scheduler=" << (policy == SCHED_RR ? "SCHED_RR" : "other")
                  << " scheduler_priority=" << priority
                  << " seed=" << RngSeedManager::GetSeed() << " run=" << RngSeedManager::GetRun() << std::endl;
    });
    Simulator::Schedule(MilliSeconds(100), &CheckStop, leftDevice, rightDevice);
    Simulator::Schedule(Seconds(durationSeconds), &StopModel, leftDevice, rightDevice);
    Simulator::Run();
    Simulator::Destroy();
    std::cout << "stopped reason=" << (stopRequested ? "signal" : "duration") << std::endl;
    return 0;
}
